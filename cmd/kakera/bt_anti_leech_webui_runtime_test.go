package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestBTAntiLeechRuntimeBehaviorNode(t *testing.T) {
	defer goleak.VerifyNone(t)

	nodePath, err := exec.LookPath("node")
	if err != nil {
		if strings.TrimSpace(os.Getenv("KAKERA_REQUIRE_NODE")) == "1" {
			t.Fatalf("KAKERA_REQUIRE_NODE=1 but node was not found in PATH: %v", err)
		}
		t.Skip("node not installed; skipping JS VM runtime tests")
	}
	assetsDir, err := filepath.Abs(filepath.Join("..", "..", "internal", "entry", "webui", "assets"))
	if err != nil {
		t.Fatalf("resolve assets dir: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, nodePath, "-", assetsDir)
	cmd.Stdin = strings.NewReader(btAntiLeechNodeHarness)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("node runtime test failed: %v\nstdout:\n%s\nstderr:\n%s", err, outBuf.String(), errBuf.String())
	}
}

const btAntiLeechNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

// Minimal DOM shim that rejects XSS sinks loudly.
function matchesSelector(el, sel) {
  if (!el || el.nodeType !== 1) return false;
  sel = sel.trim();
  const attrMatch = /^\[([a-zA-Z0-9_-]+)(?:="([^"]*)")?\]$/.exec(sel);
  if (attrMatch) {
    const val = el.getAttribute(attrMatch[1]);
    if (val === null) return false;
    return attrMatch[2] === undefined ? true : val === attrMatch[2];
  }
  if (sel.startsWith(".")) {
    return el.classList.contains(sel.slice(1));
  }
  if (sel.startsWith("#")) {
    return el.id === sel.slice(1);
  }
  return el.tagName.toLowerCase() === sel.toLowerCase();
}

function matchesCompound(el, sel) {
  const parts = sel.match(/([.#]?[a-zA-Z0-9_-]+|\[[a-zA-Z0-9_-]+(?:="[^"]*")?\])/g);
  if (!parts || parts.length === 0) return false;
  return parts.every((p) => matchesSelector(el, p));
}

function matchesChain(el, selectorList) {
  const groups = selectorList.split(",").map((s) => s.trim()).filter(Boolean);
  for (const g of groups) {
    const tokens = g.split(/\s+/).filter(Boolean);
    if (tokens.length === 0) continue;
    let cur = el;
    let idx = tokens.length - 1;
    if (!matchesCompound(cur, tokens[idx])) continue;
    idx--;
    while (idx >= 0 && cur.parentNode) {
      cur = cur.parentNode;
      if (matchesCompound(cur, tokens[idx])) idx--;
    }
    if (idx < 0) return true;
  }
  return false;
}

class FakeClassList {
  constructor(el) { this._el = el; }
  _parts() { return String(this._el.className || "").split(/\s+/).filter(Boolean); }
  contains(c) { return this._parts().includes(c); }
  add(...cs) {
    const s = new Set(this._parts());
    for (const c of cs) if (c) s.add(c);
    this._el.className = Array.from(s).join(" ");
  }
  remove(...cs) {
    const s = new Set(this._parts());
    for (const c of cs) s.delete(c);
    this._el.className = Array.from(s).join(" ");
  }
  toggle(c, force) {
    const has = this.contains(c);
    const next = force === undefined ? !has : Boolean(force);
    if (next) this.add(c); else this.remove(c);
    return next;
  }
}

class FakeElement {
  constructor(tagName) {
    this.nodeType = 1;
    this.tagName = String(tagName || "div").toUpperCase();
    this.className = "";
    this.classList = new FakeClassList(this);
    this.children = [];
    this.parentNode = null;
    this._attrs = new Map();
    this._listeners = new Map();
    this._text = "";
    this.style = { setProperty() {}, removeProperty() {} };
    this.value = "";
    this.checked = false;
    this.disabled = false;
    this.type = "";
    this.href = "";
    this.title = "";
    this.placeholder = "";
    this.id = "";
    this.validity = { badInput: false };
    this.selectionStart = 0;
    this.selectionEnd = 0;
  }
  get textContent() {
    if (this.children.length === 0) return this._text;
    return this.children.map((c) => c.textContent).join("");
  }
  set textContent(v) {
    this.children = [];
    this._text = v === undefined || v === null ? "" : String(v);
  }
  set innerHTML(_v) { throw new Error("forbidden innerHTML write"); }
  set outerHTML(_v) { throw new Error("forbidden outerHTML write"); }
  insertAdjacentHTML() { throw new Error("forbidden insertAdjacentHTML call"); }
  setAttribute(k, v) {
    const val = String(v);
    this._attrs.set(k, val);
    if (k === "id") this.id = val;
    if (k === "class") this.className = val;
    if (k === "title") this.title = val;
  }
  getAttribute(k) {
    if (k === "id") return this.id || null;
    if (k === "class") return this.className || null;
    return this._attrs.has(k) ? this._attrs.get(k) : null;
  }
  hasAttribute(k) { return this._attrs.has(k); }
  removeAttribute(k) { this._attrs.delete(k); }
  appendChild(child) {
    if (!child) return child;
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.children.push(child);
    return child;
  }
  append(...nodes) {
    for (const n of nodes) {
      if (typeof n === "string") {
        this.appendChild({ nodeType: 3, textContent: n, parentNode: this });
      } else if (n) {
        this.appendChild(n);
      }
    }
  }
  prepend(...nodes) {
    for (let i = nodes.length - 1; i >= 0; i--) {
      const n = nodes[i];
      if (!n) continue;
      if (n.parentNode) n.parentNode.removeChild(n);
      n.parentNode = this;
      this.children.unshift(n);
    }
  }
  insertBefore(node, ref) {
    if (!ref) return this.appendChild(node);
    const idx = this.children.indexOf(ref);
    if (idx === -1) return this.appendChild(node);
    if (node.parentNode) node.parentNode.removeChild(node);
    node.parentNode = this;
    this.children.splice(idx, 0, node);
    return node;
  }
  removeChild(child) {
    const idx = this.children.indexOf(child);
    if (idx !== -1) {
      this.children.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  replaceChildren(...nodes) {
    for (const c of this.children) c.parentNode = null;
    this.children = [];
    this._text = "";
    this.append(...nodes);
  }
  addEventListener(type, fn) {
    if (!this._listeners.has(type)) this._listeners.set(type, []);
    this._listeners.get(type).push(fn);
  }
  removeEventListener(type, fn) {
    const arr = this._listeners.get(type);
    if (!arr) return;
    const idx = arr.indexOf(fn);
    if (idx !== -1) arr.splice(idx, 1);
  }
  dispatchEvent(ev) {
    ev.target = ev.target || this;
    ev.currentTarget = this;
    const arr = this._listeners.get(ev.type) || [];
    for (const fn of arr.slice()) fn(ev);
    return !ev.defaultPrevented;
  }
  click() {
    if (this.disabled) return;
    const ev = { type: "click", defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
    this.dispatchEvent(ev);
  }
  focus() { doc.activeElement = this; }
  setSelectionRange(a, b) { this.selectionStart = a; this.selectionEnd = b; }
  querySelectorAll(sel) {
    const out = [];
    const walk = (node) => {
      for (const c of node.children || []) {
        if (c.nodeType === 1) {
          if (matchesChain(c, sel)) out.push(c);
          walk(c);
        }
      }
    };
    walk(this);
    return out;
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  closest(sel) {
    let cur = this;
    while (cur && cur.nodeType === 1) {
      if (matchesChain(cur, sel)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
}

const byId = new Map();
const doc = {
  activeElement: null,
  createElement: (tag) => new FakeElement(tag),
  createTextNode: (t) => ({ nodeType: 3, textContent: String(t), parentNode: null }),
  createDocumentFragment: () => new FakeElement("fragment"),
  getElementById: (id) => byId.get(id) || null,
  write() { throw new Error("forbidden document.write call"); },
};

const enCatalog = JSON.parse(fs.readFileSync(path.join(assetsDir, "locales", "en.json"), "utf8"));
function lookupEn(key) {
  let cur = enCatalog;
  for (const part of String(key).split(".")) {
    if (cur && typeof cur === "object" && Object.prototype.hasOwnProperty.call(cur, part)) {
      cur = cur[part];
    } else {
      return undefined;
    }
  }
  return cur;
}
function formatT(key, params, fallback) {
  let entry = lookupEn(key);
  if (entry && typeof entry === "object") {
    entry = params && Number(params.count) === 1 && entry.one ? entry.one : entry.other;
  }
  let tpl = typeof entry === "string" ? entry : (fallback !== undefined ? fallback : key);
  if (params && typeof params === "object") {
    for (const [k, v] of Object.entries(params)) {
      tpl = tpl.replaceAll("{" + k + "}", String(v));
    }
  }
  return tpl;
}

class FakeBus {
  constructor() { this.m = new Map(); }
  on(ev, fn) { if (!this.m.has(ev)) this.m.set(ev, []); this.m.get(ev).push(fn); }
  emit(ev, payload) { for (const fn of this.m.get(ev) || []) fn(payload); }
}

function makeDeferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

async function flush() {
  for (let i = 0; i < 4; i++) {
    await new Promise((r) => setTimeout(r, 0));
  }
}

function makeApiError(status, code, message) {
  const err = new Error(message || ("HTTP " + status));
  err.status = status;
  err.code = code || "";
  return err;
}

function defaultSnapshot(overrides) {
  const cfg = {
    bt: {
      anti_leech: {
        enabled: true,
        mode: "ban",
        ban_ttl: "24h",
        persist_bans: true,
        use_builtin_rules: true,
        ignore_private_ips: true,
        strict_tit_for_tat: false,
        stall_upload_pause_enabled: false,
        stall_upload_timeout: "10m",
        stall_upload_min_bytes: "67108864",
        allowed_cidrs: [],
        blocked_cidrs: [],
        allowed_peer_ids: [],
        blocked_peer_ids: [],
        allowed_client_names: [],
        blocked_client_names: [],
        rule_subscribe_urls: [],
        rule_refresh_interval: "6h",
        progress_cheat_enabled: true,
        min_torrent_size: "33554432",
        min_upload_bytes: "33554432",
        max_unreported_bytes: "67108864",
        max_progress_diff: 0.1,
        max_rewind_diff: 0.05,
        max_upload_ratio: 1.1,
      },
    },
  };
  return Object.assign({
    config: cfg,
    sources: {},
    tier1_fields: [],
    runtime_overrides: [],
    pending_fields: [],
    config_file: "/tmp/kakera.yaml",
    version: "test",
  }, overrides || {});
}

async function runRuntimeConfigTests() {
  const registered = new Map();
  const bus = new FakeBus();
  const calls = [];
  let hostRefreshes = 0;
  let navigatedTo = "";
  let confirmResult = true;

  const sandbox = {
    console,
    Date,
    Math,
    URL,
    TextEncoder,
    Intl,
    setTimeout,
    clearTimeout,
    Element: FakeElement,
    document: doc,
    window: null,
    location: { hash: "" },
    kakera: {
      bus,
      state: { capabilities: { apiV2: true, hasRuntimeConfig: true, hasConfigReload: true } },
      t: formatT,
      showToast() {},
      showError() {},
      makeLocalizedError: (k, p, fb) => new Error(formatT(k, p, fb)),
      confirm: async () => confirmResult,
      refreshCapabilities() {},
      register: (name, mod) => registered.set(name, mod),
      apiFetch: async (url, init) => {
        calls.push({ url, method: init.method, body: init.body });
        if (init.method === "GET") return defaultSnapshot();
        if (init.method === "PATCH") {
          const snap = defaultSnapshot();
          snap.config.bt.anti_leech.max_progress_diff = init.body.patch["bt.anti_leech.max_progress_diff"];
          return { result: { applied: ["bt.anti_leech.max_progress_diff"] }, snapshot: snap };
        }
        return {};
      },
    },
  };
  sandbox.globalThis = sandbox;
  sandbox.window = sandbox;

  const ctx = vm.createContext(sandbox);
  for (const rel of ["options-schema.js", "runtime-config.js"]) {
    vm.runInContext(fs.readFileSync(path.join(assetsDir, "js", rel), "utf8"), ctx, { filename: rel });
  }

  const rtSec = sandbox.kakeraRuntimeConfig.SECTIONS.find((s) => s.id === "rt-bt-anti-leech");
  assert.ok(rtSec, "rt-bt-anti-leech section must exist");
  assert.equal(JSON.stringify(rtSec.subgroups.map((g) => g.id)), JSON.stringify(["core", "download", "lists", "progress"]));
  assert.equal(rtSec.fields.length, 25);

  let lastRendered = null;
  const saveBar = doc.createElement("div");
  const rtMod = sandbox.kakeraRuntimeConfig.create({
    kakera: sandbox.kakera,
    isActive: () => true,
    getActiveSection: () => "rt-bt-anti-leech",
    requestRender: () => {
      lastRendered = rtMod.renderSection("rt-bt-anti-leech");
      rtMod.renderSaveBar(saveBar);
    },
    requestChromeRender: () => { rtMod.renderSaveBar(saveBar); },
    navigateSection: (id) => { navigatedTo = id; },
    refreshGlobalOptions: () => {},
    refreshProxyRules: () => {},
    refreshBTBans: () => { hostRefreshes++; },
    suppressRemoteChange: () => {},
  });

  await rtMod.ensureLoaded(true);
  await flush();
  lastRendered = rtMod.renderSection("rt-bt-anti-leech");
  rtMod.renderSaveBar(saveBar);

  // Link bar navigates to bt-bans.
  const openBtn = lastRendered.querySelector('[data-rt-action="open-bt-bans"]');
  assert.ok(openBtn, "open-bt-bans button missing");
  openBtn.click();
  assert.equal(navigatedTo, "bt-bans");

  const getInput = (key) => lastRendered.querySelector('[data-rt-input="' + key + '"]');
  const getErrorText = (key) => {
    const card = lastRendered.querySelector('[data-rt-key="' + key + '"]');
    assert.ok(card, "missing card for " + key);
    const errEl = card.querySelector(".opt-error");
    return errEl && !errEl.classList.contains("hidden") ? errEl.textContent : "";
  };
  const setVal = (key, val, badInput) => {
    const inp = getInput(key);
    assert.ok(inp, "missing input for " + key);
    inp.value = val;
    inp.validity.badInput = Boolean(badInput);
    inp.dispatchEvent({ type: "input" });
  };

  // Float validation: invalid strings, bounds, badInput, and valuesEqual.
  for (const bad of ["", "   ", "NaN", "Infinity", "-Infinity", "0x1", "0", "-0", "-0.1", "1.01"]) {
    setVal("bt.anti_leech.max_progress_diff", bad, false);
    assert.ok(getErrorText("bt.anti_leech.max_progress_diff"), "expected error for max_progress_diff=" + JSON.stringify(bad));
  }
  for (const ok of ["1e-1", "0.25", "1"]) {
    setVal("bt.anti_leech.max_progress_diff", ok, false);
    assert.equal(getErrorText("bt.anti_leech.max_progress_diff"), "", "unexpected error for max_progress_diff=" + ok);
  }
  // Equivalent float clears dirty count.
  setVal("bt.anti_leech.max_progress_diff", "0.10", false);
  assert.equal(rtMod.getDirtyCount("rt-bt-anti-leech"), 0);

  // max_upload_ratio [1, 100]
  setVal("bt.anti_leech.max_upload_ratio", "0.99", false);
  assert.ok(getErrorText("bt.anti_leech.max_upload_ratio"));
  setVal("bt.anti_leech.max_upload_ratio", "100.01", false);
  assert.ok(getErrorText("bt.anti_leech.max_upload_ratio"));
  setVal("bt.anti_leech.max_upload_ratio", "1.0", false);
  assert.equal(getErrorText("bt.anti_leech.max_upload_ratio"), "");
  setVal("bt.anti_leech.max_upload_ratio", "100", false);
  assert.equal(getErrorText("bt.anti_leech.max_upload_ratio"), "");
  saveBar.querySelector('[data-rt-action="discard"]').click();
  await flush();

  // badInput survives applySnapshot with equal server value, clears on discard button.
  setVal("bt.anti_leech.max_rewind_diff", "", true);
  assert.ok(getErrorText("bt.anti_leech.max_rewind_diff"), "badInput must produce field error");
  assert.equal(rtMod.getDirtyCount("rt-bt-anti-leech"), 1);
  // Trigger refresh GET returning identical server value (0.05): badInput draft must NOT be dropped.
  lastRendered.querySelector('[data-rt-action="refresh"]').click();
  await flush();
  assert.equal(rtMod.getDirtyCount("rt-bt-anti-leech"), 1, "badInput must survive applySnapshot");
  assert.ok(getErrorText("bt.anti_leech.max_rewind_diff"), "badInput error must survive applySnapshot");

  saveBar.querySelector('[data-rt-action="discard"]').click();
  await flush();
  assert.equal(rtMod.getDirtyCount("rt-bt-anti-leech"), 0);
  assert.equal(getErrorText("bt.anti_leech.max_rewind_diff"), "");

  // badInput on env-locked float cleared when disabling temporary override.
  const lockedSnap = defaultSnapshot({
    sources: { "bt.anti_leech.max_rewind_diff": "env" },
    tier1_fields: [],
  });
  sandbox.kakera.apiFetch = async (url, init) => {
    if (init.method === "GET") return lockedSnap;
    return {};
  };
  await rtMod.ensureLoaded(true);
  await flush();
  let tempToggle = lastRendered.querySelector('[data-rt-action="temporary"]');
  assert.ok(tempToggle, "temporary override checkbox missing");
  tempToggle.checked = true;
  tempToggle.dispatchEvent({ type: "change" });
  await flush();
  setVal("bt.anti_leech.max_rewind_diff", "", true);
  assert.ok(getErrorText("bt.anti_leech.max_rewind_diff"));
  confirmResult = true;
  tempToggle = lastRendered.querySelector('[data-rt-action="temporary"]');
  tempToggle.checked = false;
  tempToggle.dispatchEvent({ type: "change" });
  await flush();
  assert.equal(getErrorText("bt.anti_leech.max_rewind_diff"), "");
  assert.equal(rtMod.getDirtyCount("rt-bt-anti-leech"), 0);

  // Duration bounds & control char check.
  for (const bad of ["0s", "-1s", "999ms", "720h1s", "1s\x07"]) {
    setVal("bt.anti_leech.ban_ttl", bad, false);
    assert.ok(getErrorText("bt.anti_leech.ban_ttl"), "expected ban_ttl error for " + JSON.stringify(bad));
  }
  for (const ok of ["1s", "720h", "1h30m"]) {
    setVal("bt.anti_leech.ban_ttl", ok, false);
    assert.equal(getErrorText("bt.anti_leech.ban_ttl"), "");
  }
  setVal("bt.anti_leech.stall_upload_timeout", "24h1s", false);
  assert.ok(getErrorText("bt.anti_leech.stall_upload_timeout"));
  setVal("bt.anti_leech.stall_upload_timeout", "24h", false);
  assert.equal(getErrorText("bt.anti_leech.stall_upload_timeout"), "");

  // ByteSize bounds & unsupported units (server default is 64M = 67108864; use distinct value for control char test).
  for (const bad of ["16383", "1T", "64MiB", "1.5M", "1025G", "32M\t", "64M\x07"]) {
    setVal("bt.anti_leech.max_unreported_bytes", bad, false);
    assert.ok(getErrorText("bt.anti_leech.max_unreported_bytes"), "expected bytesize error for " + JSON.stringify(bad));
  }
  for (const ok of ["16K", "16384", "1024G", "1099511627776"]) {
    setVal("bt.anti_leech.max_unreported_bytes", ok, false);
    assert.equal(getErrorText("bt.anti_leech.max_unreported_bytes"), "");
  }

  // CIDR list checks (zone, /33, leading-zero octet, 4097 items).
  for (const bad of ["2001:db8::1%eth0/64", "192.0.2.1/33", "192.0.2.01", "192.0.2.1\x00"]) {
    setVal("bt.anti_leech.blocked_cidrs", bad, false);
    assert.ok(getErrorText("bt.anti_leech.blocked_cidrs"), "expected CIDR error for " + JSON.stringify(bad));
  }
  setVal("bt.anti_leech.blocked_cidrs", "192.0.2.0/24\r\n::ffff:1.2.3.0/120\n2001:db8::/32", false);
  assert.equal(getErrorText("bt.anti_leech.blocked_cidrs"), "");
  setVal("bt.anti_leech.blocked_cidrs", new Array(4097).fill("192.0.2.1/32").join("\n"), false);
  assert.ok(getErrorText("bt.anti_leech.blocked_cidrs"));

  // Pattern list checks: Go RE2 inline flag allowed, bare "re:" rejected, whitespace preserved, 256B UTF-8 cap, 512 items cap.
  setVal("bt.anti_leech.blocked_client_names", "re:(?i)^leech\r\n   \r\n Foo \r\n", false);
  assert.equal(getErrorText("bt.anti_leech.blocked_client_names"), "");
  setVal("bt.anti_leech.blocked_client_names", "re:", false);
  assert.ok(getErrorText("bt.anti_leech.blocked_client_names"));
  setVal("bt.anti_leech.blocked_client_names", "中".repeat(86), false); // 258 bytes > 256
  assert.ok(getErrorText("bt.anti_leech.blocked_client_names"));
  setVal("bt.anti_leech.blocked_client_names", new Array(513).fill("p").join("\n"), false);
  assert.ok(getErrorText("bt.anti_leech.blocked_client_names"));

  // Verify whitespace preserved in PATCH payload and refreshBTBans invoked.
  if (rtMod.getDirtyCount("rt-bt-anti-leech") > 0) {
    saveBar.querySelector('[data-rt-action="discard"]').click();
    await flush();
  }
  let patchBody = null;
  sandbox.kakera.apiFetch = async (url, init) => {
    if (init.method === "GET") return defaultSnapshot();
    if (init.method === "PATCH") {
      patchBody = init.body;
      const snap = defaultSnapshot();
      for (const [k, v] of Object.entries(init.body.patch)) {
        const leaf = k.replace("bt.anti_leech.", "");
        snap.config.bt.anti_leech[leaf] = v;
      }
      return { result: { applied: Object.keys(init.body.patch) }, snapshot: snap };
    }
    return {};
  };
  await rtMod.ensureLoaded(true);
  await flush();
  setVal("bt.anti_leech.blocked_client_names", " KeepSpaces \r\n   \r\nre:(?i)xunlei", false);
  saveBar.querySelector('[data-rt-action="save"]').click();
  await flush();
  assert.equal(JSON.stringify(patchBody.patch["bt.anti_leech.blocked_client_names"]), JSON.stringify([" KeepSpaces ", "re:(?i)xunlei"]));
  assert.equal(hostRefreshes, 1, "host.refreshBTBans must run after bt.* PATCH");

  // Stage 4 fields: rule_refresh_interval [1m, 720h], rule_subscribe_urls (<=16 http/https), persist_bans bool.
  for (const bad of ["0s", "-1m", "59s", "720h1s", "6h\x07"]) {
    setVal("bt.anti_leech.rule_refresh_interval", bad, false);
    assert.ok(getErrorText("bt.anti_leech.rule_refresh_interval"), "expected rule_refresh_interval error for " + JSON.stringify(bad));
  }
  for (const ok of ["1m", "6h", "720h"]) {
    setVal("bt.anti_leech.rule_refresh_interval", ok, false);
    assert.equal(getErrorText("bt.anti_leech.rule_refresh_interval"), "", "unexpected rule_refresh_interval error for " + ok);
  }

  for (const bad of [
    "ftp://rules.example/list.txt",
    "https:///nohost",
    "http:opaque",
    "https://rules.example/list\x07.txt",
    new Array(17).fill("https://rules.example/list.txt").join("\n"),
  ]) {
    setVal("bt.anti_leech.rule_subscribe_urls", bad, false);
    assert.ok(getErrorText("bt.anti_leech.rule_subscribe_urls"), "expected rule_subscribe_urls error for " + JSON.stringify(bad));
  }
  setVal("bt.anti_leech.rule_subscribe_urls", new Array(16).fill("https://rules.example/list.txt").join("\n"), false);
  assert.equal(getErrorText("bt.anti_leech.rule_subscribe_urls"), "");

  // Patch persist_bans=false, valid rule_subscribe_urls, and rule_refresh_interval="12h".
  patchBody = null;
  const persistSel = getInput("bt.anti_leech.persist_bans");
  assert.ok(persistSel, "missing input for bt.anti_leech.persist_bans");
  persistSel.value = "false";
  persistSel.dispatchEvent({ type: "change" });
  setVal("bt.anti_leech.rule_subscribe_urls", "http://rules.example/a.txt\r\nhttps://[2001:db8::1]:8443/b.txt", false);
  setVal("bt.anti_leech.rule_refresh_interval", "12h", false);
  assert.equal(getErrorText("bt.anti_leech.rule_subscribe_urls"), "");
  assert.equal(getErrorText("bt.anti_leech.rule_refresh_interval"), "");
  saveBar.querySelector('[data-rt-action="save"]').click();
  await flush();
  assert.equal(patchBody.patch["bt.anti_leech.persist_bans"], false);
  assert.equal(
    JSON.stringify(patchBody.patch["bt.anti_leech.rule_subscribe_urls"]),
    JSON.stringify(["http://rules.example/a.txt", "https://[2001:db8::1]:8443/b.txt"])
  );
  assert.equal(patchBody.patch["bt.anti_leech.rule_refresh_interval"], "12h");
  assert.equal(hostRefreshes, 2, "host.refreshBTBans must run after Stage 4 bt.anti_leech.* PATCH");
}

async function runSettingsBTBansTests() {
  const registered = new Map();
  const bus = new FakeBus();
  const viewRoot = new FakeElement("div");
  viewRoot.id = "view-settings";
  byId.set("view-settings", viewRoot);

  const fetchCalls = [];
  const toasts = [];
  const navigated = [];
  let confirmReply = false;
  let confirmOpts = null;
  let fetchImpl = async () => ({ bt_enabled: true, anti_leech_enabled: true, mode: "ban", static_blocked_count: 2, stall_paused_count: 1, bans: [] });

  const sandbox = {
    console,
    Date,
    Math,
    URL,
    TextEncoder,
    Intl,
    setTimeout,
    clearTimeout,
    Element: FakeElement,
    document: doc,
    window: null,
    location: { hash: "" },
    kakera: {
      bus,
      state: { capabilities: { apiV2: false, hasRuntimeConfig: false } },
      t: formatT,
      showToast: (k, p, kind, fb) => toasts.push({ k, p, kind, fb }),
      showError: () => {},
      makeLocalizedError: (k, p, fb) => new Error(formatT(k, p, fb)),
      formatBytes: (n) => n + " B",
      formatTimestamp: (ts) => "TS(" + ts + ")",
      navigate: (view, param) => navigated.push([view, param]),
      confirm: async (opts) => { confirmOpts = opts; return confirmReply; },
      register: (name, mod) => registered.set(name, mod),
      rpcCall: async () => ({}),
      apiFetch: async (url, init) => {
        fetchCalls.push({ url, method: (init && init.method) || "GET", body: init && init.body });
        return fetchImpl(url, init || {});
      },
    },
  };
  sandbox.globalThis = sandbox;
  sandbox.window = sandbox;

  const ctx = vm.createContext(sandbox);
  for (const rel of ["options-schema.js", "runtime-config.js", "settings.js"]) {
    vm.runInContext(fs.readFileSync(path.join(assetsDir, "js", rel), "utf8"), ctx, { filename: rel });
  }

  const settingsMod = registered.get("settings");
  settingsMod.mount(viewRoot);

  // 1. apiV2=false -> disabled, then flip true off-section -> resets disabled->idle so visiting bt-bans loads!
  settingsMod.onViewActivate("settings", "bt-bans");
  await flush();
  assert.equal(viewRoot.querySelector("[data-bt-bans-status]").getAttribute("data-bt-bans-status"), "disabled");

  settingsMod.onViewActivate("settings", "files");
  sandbox.kakera.state.capabilities.apiV2 = true;
  settingsMod.onStateChange();
  await flush();

  const future30d = new Date(Date.now() + 720 * 3600 * 1000).toISOString();
  const past1h = new Date(Date.now() - 3600 * 1000).toISOString();
  const xss = "<script>alert(1)</script>";
  const sampleBans = {
    bt_enabled: true,
    anti_leech_enabled: true,
    mode: "log_only",
    static_blocked_count: 3,
    subscribed_cidr_count: 14,
    subscribed_peer_id_count: 2,
    subscribed_client_name_count: 5,
    stall_paused_count: 2,
    rule_subscriptions: [
      {
        url: "https://[REDACTED]@rules.example/feed-ok.json",
        cidr_count: 10,
        peer_id_count: 1,
        client_name_count: 3,
        last_attempt_at: "2026-12-22T10:00:00Z",
        last_success_at: "2026-12-22T10:00:00Z",
        not_modified: false,
      },
      {
        url: "https://rules.example/feed-304.txt",
        cidr_count: 4,
        peer_id_count: 1,
        client_name_count: 2,
        last_attempt_at: "2026-12-22T11:00:00Z",
        last_success_at: "2026-12-22T11:00:00Z",
        not_modified: true,
      },
      {
        url: "https://rules.example/feed-err.txt",
        cidr_count: 0,
        peer_id_count: 0,
        client_name_count: 0,
        last_attempt_at: "2026-12-22T12:00:00Z",
        last_error: "HTTP 500 " + xss,
      },
      {
        url: "https://rules.example/feed-pending.txt",
        cidr_count: 0,
        peer_id_count: 0,
        client_name_count: 0,
      },
    ],
    bans: [
      {
        prefix: "2001:db8::/64",
        source: "auto",
        reason: "client_name",
        rule: xss,
        client_name: xss,
        peer_id: "-XL0012-" + xss,
        info_hash: "0123456789abcdef0123456789abcdef01234567",
        uploaded_bytes: 2048,
        banned_at: "2026-12-19T00:00:00Z",
        expires_at: future30d,
      },
      {
        prefix: "192.0.2.10/32",
        source: "manual",
        reason: "manual",
        rule: "operator-block",
        client_name: "",
        peer_id: "",
        info_hash: "",
        uploaded_bytes: 0,
        banned_at: "2026-12-18T00:00:00Z",
        expires_at: past1h,
      },
      {
        prefix: "198.51.100.7/32",
        source: "auto",
        reason: "progress_rewind",
        rule: "progress_rewind",
        client_name: "OnlyName",
        peer_id: "",
        info_hash: "abcdef012345",
        uploaded_bytes: 512,
        banned_at: "",
        expires_at: "",
      },
    ],
  };

  fetchImpl = async (url, init) => {
    if (url === "/api/v2/bt/bans" && (!init.method || init.method === "GET")) return sampleBans;
    return {};
  };

  // Navigate via sidebar button.
  viewRoot.querySelector('[data-settings-section="bt-bans"]').click();
  await flush();
  assert.equal(viewRoot.querySelector("[data-bt-bans-status]").getAttribute("data-bt-bans-status"), "ready");

  // 2. log_only keeps manual ban form enabled!
  assert.equal(viewRoot.querySelector("[data-bt-ban-prefix]").disabled, false);
  assert.equal(viewRoot.querySelector("[data-bt-ban-submit]").disabled, false);

  // 3. XSS payload rendered strictly as textContent (zero <script> elements).
  assert.equal(viewRoot.querySelectorAll("script").length, 0);
  assert.ok(viewRoot.querySelector('[data-bt-stat="subscribed-cidrs"]').textContent.includes("14"));
  assert.ok(viewRoot.querySelector('[data-bt-stat="subscribed-patterns"]').textContent.includes("7"));
  const subRows = viewRoot.querySelectorAll("[data-bt-rule-sub-row]");
  assert.equal(subRows.length, 4, "expected 4 external rule subscription rows");
  assert.equal(subRows[0].querySelector("[data-bt-rule-sub-status]").getAttribute("data-bt-rule-sub-status"), "ok");
  assert.equal(subRows[1].querySelector("[data-bt-rule-sub-status]").getAttribute("data-bt-rule-sub-status"), "not_modified");
  assert.equal(subRows[2].querySelector("[data-bt-rule-sub-status]").getAttribute("data-bt-rule-sub-status"), "error");
  assert.ok(subRows[2].textContent.includes("HTTP 500 " + xss), "last_error must render as safe textContent");
  assert.equal(subRows[3].querySelector("[data-bt-rule-sub-status]").getAttribute("data-bt-rule-sub-status"), "pending");
  assert.equal(viewRoot.querySelector("[data-bt-rules-refresh]").disabled, false);

  const ipv6Row = viewRoot.querySelector('[data-bt-ban-row="2001:db8::/64"]');
  assert.ok(ipv6Row.textContent.includes(xss));
  assert.ok(ipv6Row.textContent.includes("29d") || ipv6Row.textContent.includes("30d"));

  // Past expiry displays "Expired" (never negative); empty expiry displays "--".
  const manualRow = viewRoot.querySelector('[data-bt-ban-row="192.0.2.10/32"]');
  assert.ok(manualRow.textContent.includes("Expired"));
  assert.equal(manualRow.textContent.includes("-"), true); // only from IP/date/operator-block, never "-1h"
  assert.equal(manualRow.textContent.includes("-1h"), false);
  const onlyNameRow = viewRoot.querySelector('[data-bt-ban-row="198.51.100.7/32"]');
  assert.ok(onlyNameRow.textContent.includes("OnlyName"));

  // 4. Quick config link navigates to rt-bt-anti-leech.
  viewRoot.querySelector("[data-bt-ban-config-link]").click();
  assert.deepEqual(navigated[0], ["settings", "rt-bt-anti-leech"]);
  viewRoot.querySelector('[data-settings-section="bt-bans"]').click();
  await flush();

  // 5. In-place live filter across all 6 fields preserves input identity.
  const filterInput = viewRoot.querySelector("[data-bt-ban-filter]");
  for (const [q, wantCount] of [
    ["2001:db8::", 1],
    ["progress_rewind", 1],
    ["operator-block", 1],
    ["OnlyName", 1],
    ["0123456789abcdef0123", 1],
    ["-XL0012-", 1],
    ["nomatch", 0],
    ["", 3],
  ]) {
    filterInput.value = q;
    filterInput.dispatchEvent({ type: "input" });
    assert.strictEqual(viewRoot.querySelector("[data-bt-ban-filter]"), filterInput, "filter input must update in place");
    assert.equal(viewRoot.querySelectorAll("[data-bt-ban-row]").length, wantCount, "filter mismatch for " + q);
  }

  // 6. Manual ban validation (invalid /33 & /129 vs range /24, /48, ::ffff:/64, zone, padding, TTL, UTF-8 reason).
  const setForm = (prefix, ttl, reason) => {
    const p = viewRoot.querySelector("[data-bt-ban-prefix]");
    const t = viewRoot.querySelector("[data-bt-ban-ttl]");
    const r = viewRoot.querySelector("[data-bt-ban-reason]");
    p.value = prefix; p.dispatchEvent({ type: "input" });
    t.value = ttl; t.dispatchEvent({ type: "input" });
    r.value = reason; r.dispatchEvent({ type: "input" });
  };
  const submitForm = async () => {
    const form = viewRoot.querySelector(".bt-bans-form");
    form.dispatchEvent({ type: "submit", defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } });
    await flush();
  };
  const formErr = () => {
    const el = viewRoot.querySelector(".bt-bans-form-error");
    return el && !el.classList.contains("hidden") ? el.textContent : "";
  };

  setForm("203.0.113.10/33", "", "");
  await submitForm();
  assert.ok(formErr().includes("valid IPv4/IPv6"), "expected errPrefixInvalid for /33, got: " + formErr());

  setForm("2001:db8::/129", "", "");
  await submitForm();
  assert.ok(formErr().includes("valid IPv4/IPv6"), "expected errPrefixInvalid for /129, got: " + formErr());

  setForm("192.0.2.0/24", "", "");
  await submitForm();
  assert.ok(formErr().includes("Static Blocked CIDRs"), "expected errPrefixRange for /24, got: " + formErr());

  setForm("::ffff:c000:0201/64", "", "");
  await submitForm();
  assert.ok(formErr().includes("Static Blocked CIDRs"), "expected errPrefixRange for ::ffff:/64, got: " + formErr());

  // Editing clears stale error in place.
  const pEl = viewRoot.querySelector("[data-bt-ban-prefix]");
  pEl.value = "2001:db8::/64"; pEl.dispatchEvent({ type: "input" });
  assert.equal(formErr(), "");

  setForm("2001:db8::/64", "0s", "");
  await submitForm();
  assert.ok(formErr().includes("1s and 720h"));

  setForm("2001:db8::/64", "", "中".repeat(43)); // 129 UTF-8 bytes > 128
  await submitForm();
  assert.ok(formErr().includes("128 UTF-8 bytes"));

  // Valid submit omits empty optional fields (never sends null).
  fetchCalls.length = 0;
  setForm("2001:db8::/64", "", "");
  await submitForm();
  const postCall = fetchCalls.find((c) => c.method === "POST");
  assert.ok(postCall, "expected POST /api/v2/bt/bans");
  assert.equal(JSON.stringify(Object.keys(postCall.body)), JSON.stringify(["prefix"]));
  assert.equal(postCall.body.prefix, "2001:db8::/64");

  // 409 illegal_state keeps error and reloads snapshot.
  fetchCalls.length = 0;
  fetchImpl = async (url, init) => {
    if (init.method === "POST") throw makeApiError(409, "illegal_state", "anti-leech disabled");
    return { bt_enabled: true, anti_leech_enabled: false, mode: "log_only", static_blocked_count: 0, stall_paused_count: 0, bans: [] };
  };
  setForm("203.0.113.5", "", "");
  await submitForm();
  assert.ok(formErr().includes("anti-leech disabled"));
  assert.ok(fetchCalls.some((c) => c.method === "GET" && c.url === "/api/v2/bt/bans"));
  assert.equal(viewRoot.querySelector("[data-bt-ban-prefix]").disabled, true);

  // Restore ready state, test Unban IPv6 /64 URL encoding + mutatingAction + concurrent refresh guard.
  const delDef = makeDeferred();
  fetchCalls.length = 0;
  fetchImpl = async (url, init) => {
    if (init.method === "DELETE") return delDef.promise;
    return sampleBans;
  };
  viewRoot.querySelector("[data-bt-ban-refresh]").click();
  await flush();
  viewRoot.querySelector('[data-bt-ban-unban="2001:db8::/64"]').click();
  await flush();
  // During unban, Ban button must NOT say "Banning...".
  assert.equal(viewRoot.querySelector("[data-bt-ban-submit]").textContent, "Ban Prefix");
  assert.equal(viewRoot.querySelector("[data-bt-ban-submit]").disabled, true);
  // Concurrent top-bar refresh must be ignored while mutating.
  const beforeGets = fetchCalls.filter((c) => c.method === "GET").length;
  viewRoot.querySelector(".settings-header-actions button").click();
  await flush();
  assert.equal(fetchCalls.filter((c) => c.method === "GET").length, beforeGets);

  delDef.resolve({ removed: false });
  await flush();
  const delCall = fetchCalls.find((c) => c.method === "DELETE");
  assert.equal(delCall.url, "/api/v2/bt/bans?prefix=2001%3Adb8%3A%3A%2F64");
  assert.equal(viewRoot.querySelector("[data-bt-ban-submit]").disabled, false);
  assert.ok(toasts.some((t) => t.k === "btBans.toastAlreadyRemoved"));

  // Clear All confirm cancel vs confirm.
  fetchCalls.length = 0;
  confirmReply = false;
  viewRoot.querySelector("[data-bt-ban-clear]").click();
  await flush();
  assert.equal(confirmOpts.danger, true);
  assert.equal(fetchCalls.filter((c) => c.method === "DELETE").length, 0);

  confirmReply = true;
  fetchImpl = async (url, init) => {
    if (init.method === "DELETE") return { cleared: 3 };
    return Object.assign({}, sampleBans, { bans: [] });
  };
  viewRoot.querySelector("[data-bt-ban-clear]").click();
  await flush();
  assert.ok(fetchCalls.some((c) => c.method === "DELETE" && c.url === "/api/v2/bt/bans?all=true"));

  // Degradation: 401, 501 not_configured, 503 error, 404 disabled, !bt_enabled mode="—".
  for (const [err, wantStatus] of [
    [makeApiError(401, "unauthorized", "auth"), "auth"],
    [makeApiError(501, "not_configured", "not configured"), "not_implemented"],
    [makeApiError(503, "unavailable", "down"), "error"],
    [makeApiError(404, "not_found", "missing"), "disabled"],
  ]) {
    fetchImpl = async () => { throw err; };
    viewRoot.querySelector("[data-bt-ban-refresh]").click();
    await flush();
    assert.equal(viewRoot.querySelector("[data-bt-bans-status]").getAttribute("data-bt-bans-status"), wantStatus);
  }

  fetchImpl = async () => ({ bt_enabled: false, anti_leech_enabled: false, mode: "", static_blocked_count: 0, stall_paused_count: 0, bans: [], rule_subscriptions: [] });
  viewRoot.querySelector("[data-bt-ban-refresh]").click();
  await flush();
  assert.ok(viewRoot.textContent.includes("—"));
  assert.equal(viewRoot.querySelector("[data-bt-ban-prefix]").disabled, true);
  assert.equal(viewRoot.querySelector("[data-bt-rules-refresh]").disabled, true, "refresh rules must be disabled when BT is disabled");

  // 7. External Rule Subscriptions refresh button: disabled with 0 subs or anti-leech disabled; POST /api/v2/bt/rules/refresh flows.
  fetchImpl = async () => ({
    bt_enabled: true,
    anti_leech_enabled: true,
    mode: "ban",
    static_blocked_count: 0,
    subscribed_cidr_count: 0,
    subscribed_peer_id_count: 0,
    subscribed_client_name_count: 0,
    stall_paused_count: 0,
    bans: [],
    rule_subscriptions: [],
  });
  viewRoot.querySelector("[data-bt-ban-refresh]").click();
  await flush();
  assert.equal(viewRoot.querySelector("[data-bt-rules-refresh]").disabled, true, "refresh rules disabled with 0 subscriptions");
  assert.equal(viewRoot.querySelectorAll("[data-bt-rule-sub-row]").length, 0);

  // Anti-leech disabled with configured subscriptions -> button still disabled.
  fetchImpl = async () => Object.assign({}, sampleBans, { anti_leech_enabled: false });
  viewRoot.querySelector("[data-bt-ban-refresh]").click();
  await flush();
  assert.equal(viewRoot.querySelector("[data-bt-rules-refresh]").disabled, true, "refresh rules disabled when anti-leech disabled");

  // Success refresh (no feed errors) + in-flight mutatingAction label + reload GET.
  const refDef = makeDeferred();
  const refreshedSnapshot = Object.assign({}, sampleBans, {
    subscribed_cidr_count: 20,
    subscribed_peer_id_count: 3,
    subscribed_client_name_count: 6,
    rule_subscriptions: [sampleBans.rule_subscriptions[0]],
  });
  fetchImpl = async () => sampleBans;
  viewRoot.querySelector("[data-bt-ban-refresh]").click();
  await flush();
  fetchCalls.length = 0;
  toasts.length = 0;
  fetchImpl = async (url, init) => {
    if (url === "/api/v2/bt/rules/refresh" && init.method === "POST") return refDef.promise;
    return refreshedSnapshot;
  };
  viewRoot.querySelector("[data-bt-rules-refresh]").click();
  await flush();
  assert.equal(viewRoot.querySelector("[data-bt-rules-refresh]").textContent, "Refreshing...");
  assert.equal(viewRoot.querySelector("[data-bt-rules-refresh]").disabled, true);
  assert.equal(viewRoot.querySelector("[data-bt-ban-submit]").textContent, "Ban Prefix");
  assert.equal(viewRoot.querySelector("[data-bt-ban-submit]").disabled, true);

  refDef.resolve({
    subscribed_cidr_count: 20,
    subscribed_peer_id_count: 3,
    subscribed_client_name_count: 6,
    rule_subscriptions: [sampleBans.rule_subscriptions[0]],
  });
  await flush();
  assert.ok(fetchCalls.some((c) => c.method === "POST" && c.url === "/api/v2/bt/rules/refresh"));
  assert.ok(fetchCalls.some((c) => c.method === "GET" && c.url === "/api/v2/bt/bans"));
  assert.ok(toasts.some((t) => t.k === "btBans.toastRulesRefreshed" && t.kind === "ok" && t.p.cidrs === 20 && t.p.patterns === 9));
  assert.ok(viewRoot.querySelector('[data-bt-stat="subscribed-cidrs"]').textContent.includes("20"));
  assert.ok(viewRoot.querySelector('[data-bt-stat="subscribed-patterns"]').textContent.includes("9"));

  // Partial feed error triggers warn toast.
  toasts.length = 0;
  fetchImpl = async (url, init) => {
    if (url === "/api/v2/bt/rules/refresh" && init.method === "POST") {
      return {
        subscribed_cidr_count: 10,
        subscribed_peer_id_count: 1,
        subscribed_client_name_count: 3,
        rule_subscriptions: sampleBans.rule_subscriptions,
      };
    }
    return sampleBans;
  };
  viewRoot.querySelector("[data-bt-rules-refresh]").click();
  await flush();
  assert.ok(toasts.some((t) => t.k === "btBans.toastRulesRefreshedWarn" && t.kind === "warn" && t.p.errors === 1));

  // 409 illegal_state keeps section error notice and reloads snapshot.
  fetchCalls.length = 0;
  fetchImpl = async (url, init) => {
    if (url === "/api/v2/bt/rules/refresh" && init.method === "POST") {
      throw makeApiError(409, "illegal_state", "bt disabled");
    }
    return Object.assign({}, sampleBans, { anti_leech_enabled: false });
  };
  viewRoot.querySelector("[data-bt-rules-refresh]").click();
  await flush();
  assert.ok(fetchCalls.some((c) => c.method === "GET" && c.url === "/api/v2/bt/bans"));
  assert.ok(viewRoot.textContent.includes("bt disabled"));
  assert.equal(viewRoot.querySelector("[data-bt-rules-refresh]").disabled, true);

  // 503 general error renders section error without losing data.
  fetchImpl = async () => sampleBans;
  viewRoot.querySelector("[data-bt-ban-refresh]").click();
  await flush();
  fetchImpl = async (url, init) => {
    if (url === "/api/v2/bt/rules/refresh" && init.method === "POST") {
      throw makeApiError(503, "engine_closed", "engine closed");
    }
    return sampleBans;
  };
  viewRoot.querySelector("[data-bt-rules-refresh]").click();
  await flush();
  assert.ok(viewRoot.textContent.includes("engine closed"));
  assert.equal(viewRoot.querySelector("[data-bt-bans-status]").getAttribute("data-bt-bans-status"), "ready");
}

Promise.resolve()
  .then(runRuntimeConfigTests)
  .then(runSettingsBTBansTests)
  .then(() => { console.log("OK"); })
  .catch((err) => { console.error(err); process.exit(1); });
`
