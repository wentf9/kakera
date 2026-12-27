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

func TestWebUIJSValidators_ProxyRedactionAndPrometheusLexerNode(t *testing.T) {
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
	cmd.Stdin = strings.NewReader(webuiJSValidatorsNodeHarness)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("node validator test failed: %v\nstdout:\n%s\nstderr:\n%s", err, outBuf.String(), errBuf.String())
	}
}

const webuiJSValidatorsNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

const modules = new Map();
const sandbox = {
  console,
  URL,
  URLSearchParams,
  TextEncoder,
  Promise,
  Set,
  Map,
  RegExp,
  Number,
  String,
  Boolean,
  Array,
  Object,
  Error,
  Date,
  Math,
  isNaN,
  isFinite,
  encodeURIComponent,
  decodeURIComponent,
  kakera: {
    register(name, mod) {
      modules.set(name, mod);
    },
    t(_key, _params, fallback) {
      return fallback || "";
    },
    state: { capabilities: {} },
    formatErrorDetail(err) {
      return String(err && err.message ? err.message : "");
    },
  },
};
sandbox.globalThis = sandbox;
sandbox.window = sandbox;
const ctx = vm.createContext(sandbox);

for (const rel of ["js/options-schema.js", "js/runtime-config.js", "js/automation.js", "js/settings.js", "js/status.js"]) {
  const full = path.join(assetsDir, rel);
  vm.runInContext(fs.readFileSync(full, "utf8"), ctx, { filename: rel });
}

const rtValidate = sandbox.kakeraRuntimeConfig.validateProxyUrl;
const settingsValidate = modules.get("settings").validateProxyUrlInput;
const statusMod = modules.get("status");

assert.equal(typeof rtValidate, "function");
assert.equal(typeof settingsValidate, "function");
assert.equal(typeof statusMod.parsePrometheusLine, "function");
assert.equal(typeof statusMod.parsePrometheusText, "function");

for (const bad of [
  "http://%5BREDACTED%5D%ZZ@127.0.0.1:8080",
  "https://%5Bredacted%5D%ZZ:pass@127.0.0.1:8080",
  "socks5://user:%ZZ@127.0.0.1:1080",
  "socks5h://%E0%A4%A@127.0.0.1:1080",
]) {
  const rtRes = rtValidate(bad);
  assert.equal(rtRes.ok, false, "runtime-config.js must reject malformed percent-encoding: " + bad);
  assert.equal(rtRes.error && rtRes.error.key, "rt.err.invalidProxyUrl", "runtime-config.js wrong error key for " + bad);

  const stErr = settingsValidate(bad);
  assert.ok(stErr !== null, "settings.js must reject malformed percent-encoding: " + bad);
  assert.equal(stErr.key, "proxy.errInvalidProxyUrl", "settings.js wrong error key for " + bad);
}

for (const redacted of [
  "http://[REDACTED]:pass@127.0.0.1:8080",
  "http://%5BREDACTED%5D:pass@127.0.0.1:8080",
  "socks5://user:%2A%2A%2A@127.0.0.1:1080",
]) {
  const rtRes = rtValidate(redacted);
  assert.equal(rtRes.ok, false, "runtime-config.js must reject redacted userinfo: " + redacted);
  assert.equal(rtRes.error && rtRes.error.key, "rt.err.redactedNotAllowed");

  const stErr = settingsValidate(redacted);
  assert.ok(stErr !== null, "settings.js must reject redacted userinfo: " + redacted);
  assert.equal(stErr.key, "proxy.errRedactedUrlNotAllowed");
}

for (const valid of [
  "http://127.0.0.1:8080",
  "https://user:p%40ss@proxy.example.com:8443",
  "socks5://[::1]:1080",
  "socks5h://user:pass@127.0.0.1:1080",
]) {
  const rtRes = rtValidate(valid);
  assert.equal(rtRes.ok, true, "runtime-config.js must accept valid proxy URL: " + valid);
  assert.equal(settingsValidate(valid), null, "settings.js must accept valid proxy URL: " + valid);
}

assert.equal(statusMod.parsePrometheusLine("  # comment"), null);
assert.equal(statusMod.parsePrometheusLine(""), null);
const scalar = statusMod.parsePrometheusLine("kakera_tasks_total 42");
assert.equal(scalar.name, "kakera_tasks_total");
assert.equal(scalar.labels, null);
assert.equal(scalar.value, 42);
const emptyLbl = statusMod.parsePrometheusLine("kakera_empty_labels{} +Inf");
assert.equal(emptyLbl.name, "kakera_empty_labels");
assert.equal(emptyLbl.labels, null);
assert.equal(emptyLbl.value, Infinity);
const withEscapes = statusMod.parsePrometheusLine(
  'kakera_http_req{path="/a\\"b\\\\c\\nd",code="200",} 7 1700000000 # {trace_id="abc"} 1'
);
assert.equal(withEscapes.name, "kakera_http_req");
assert.equal(withEscapes.value, 7);
assert.equal(withEscapes.labels.path, '/a"b\\c\nd');
assert.equal(withEscapes.labels.code, "200");
assert.equal(statusMod.parsePrometheusLine('kakera_bad{a="unterminated} 1'), null);
assert.equal(statusMod.parsePrometheusLine('kakera_bad{a="1\\'), null);
assert.equal(statusMod.parsePrometheusLine('kakera_bad{a="1"}1'), null);

const validateCompatPrefix = sandbox.kakeraRuntimeConfig.validateCompatPathPrefix;
const compatOverlap = sandbox.kakeraRuntimeConfig.compatMountPathsOverlap;
assert.equal(typeof validateCompatPrefix, "function");
assert.equal(typeof compatOverlap, "function");

for (const okPrefix of ["", "/qb", "/tr", "/arr/qb-v2", "/dl_1/v1.0/~user", "/api2", "/jsonrpc-proxy", "/" + "a".repeat(127)]) {
  const res = validateCompatPrefix(okPrefix);
  assert.equal(res.ok, true, "validateCompatPathPrefix should accept: " + okPrefix);
}
for (const badPrefix of [
  "/",
  "qb",
  "/qb/",
  "/a//b",
  "/.",
  "/..",
  "/a/../b",
  " /qb",
  "/qb ",
  "/q b",
  "/qb?x=1",
  "/qb#frag",
  "/qb\\sub",
  "/qb%2f..",
  "/jsonrpc",
  "/jsonrpc/x",
  "/healthz",
  "/metrics",
  "/debug",
  "/debug/pprof",
  "/api",
  "/api/v2",
  "/API/v2",
  "/" + "a".repeat(128),
  "/qb\n",
  "/[REDACTED]",
]) {
  const res = validateCompatPrefix(badPrefix);
  assert.equal(res.ok, false, "validateCompatPathPrefix must reject: " + badPrefix);
}
assert.equal(compatOverlap("", ""), false);
assert.equal(compatOverlap("/qb", "/tr"), false);
assert.equal(compatOverlap("/arr", "/arr"), false);
assert.equal(compatOverlap("/transmission/rpc", ""), true);
assert.equal(compatOverlap("/qb", "/qb/api/v2"), true);
assert.equal(compatOverlap("/qb", "/qb/api/v2/torrents"), true);
assert.equal(compatOverlap("/arr/transmission/rpc", "/arr"), true);

const validateCompatUser = sandbox.kakeraRuntimeConfig.validateCompatUsername;
assert.equal(typeof validateCompatUser, "function");
for (const okUser of ["", "admin", " sonarr ", "a".repeat(128)]) {
  const res = validateCompatUser(okUser);
  assert.equal(res.ok, true, "validateCompatUsername should accept: " + okUser);
}
assert.equal(validateCompatUser(" sonarr ").value, "sonarr");
for (const [badUser, wantKey] of [
  ["user:name", "rt.err.compatUsernameColon"],
  [":admin", "rt.err.compatUsernameColon"],
  ["admin:", "rt.err.compatUsernameColon"],
  ["   ", "rt.err.whitespaceOnly"],
  ["bad\tuser", "rt.err.controlChars"],
  ["bad\nuser", "rt.err.controlChars"],
  ["[REDACTED]", "rt.err.redactedNotAllowed"],
  ["u".repeat(129), "rt.err.tooLong"],
]) {
  const res = validateCompatUser(badUser);
  assert.equal(res.ok, false, "validateCompatUsername must reject: " + badUser);
  assert.equal(res.error && res.error.key, wantKey, "wrong error key for: " + badUser);
}

const validateWatchDirs = sandbox.kakeraRuntimeConfig.validateWatchDirs;
assert.equal(typeof validateWatchDirs, "function");

const okWatch = validateWatchDirs([
  { id: "main-1", path: "/watch/main", tags: "pt, 1080p", patterns: ".TORRENT, .magnet" },
  { id: "anime_2", path: "/watch/anime", enabled: false, category: "anime/2026", on_success: "move", on_error: "keep", patterns: "" },
]);
assert.equal(okWatch.ok, true, "validateWatchDirs should accept valid dirs");
assert.equal(okWatch.value.length, 2);
assert.deepEqual(Array.from(okWatch.value[0].tags), ["pt", "1080p"]);
assert.deepEqual(Array.from(okWatch.value[0].patterns), [".torrent", ".magnet"]);
assert.equal(okWatch.value[0].on_success, "rename");
assert.equal(okWatch.value[1].enabled, false);
assert.deepEqual(Array.from(okWatch.value[1].patterns), [".torrent", ".magnet", ".urls", ".txt"]);

for (const [rows, wantKey] of [
  [[{ id: "", path: "/watch/a" }], "rt.err.watchDirInvalidId"],
  [[{ id: "bad/id", path: "/watch/a" }], "rt.err.watchDirInvalidId"],
  [[{ id: "..", path: "/watch/a" }], "rt.err.watchDirInvalidId"],
  [[{ id: "dup", path: "/watch/a" }, { id: "dup", path: "/watch/b" }], "rt.err.watchDirDuplicateId"],
  [[{ id: "a", path: "   " }], "rt.err.watchDirEmptyPath"],
  [[{ id: "a", path: "/watch/a/" }, { id: "b", path: "/watch//a/." }], "rt.err.watchDirDuplicatePath"],
  [[{ id: "a", path: "/watch/a", save_dir: "  " }], "rt.err.watchDirInvalidSaveDir"],
  [[{ id: "a", path: "/watch/a", category: "movies/../x" }], "rt.err.watchDirInvalidCategory"],
  [[{ id: "a", path: "/watch/a", tags: ["bad,tag"] }], "rt.err.watchDirInvalidTag"],
  [[{ id: "a", path: "/watch/a", on_success: "archive" }], "rt.err.watchDirInvalidOnSuccess"],
  [[{ id: "a", path: "/watch/a", on_error: "delete" }], "rt.err.watchDirInvalidOnError"],
  [[{ id: "a", path: "/watch/a", patterns: "torrent" }], "rt.err.watchDirInvalidPattern"],
  [[{ id: "a", path: "/watch/a", patterns: ".a/b" }], "rt.err.watchDirInvalidPattern"],
]) {
  const res = validateWatchDirs(rows);
  assert.equal(res.ok, false, "validateWatchDirs must reject: " + JSON.stringify(rows));
  assert.equal(res.error && res.error.key, wantKey, "wrong error key for: " + JSON.stringify(rows));
}

const validateFieldByKey = sandbox.kakeraRuntimeConfig.validateFieldByKey;
assert.equal(typeof validateFieldByKey, "function");

// 校验新增的 network 认证字段与 streaming.* 字段（11 项）。
assert.equal(validateFieldByKey("network.cookies_file", "").ok, true);
assert.equal(validateFieldByKey("network.cookies_file", "/etc/kakera/cookies.txt").ok, true);
assert.equal(validateFieldByKey("network.cookies_file", "   ").error.key, "rt.err.whitespaceOnly");
assert.equal(validateFieldByKey("network.cookies_file", "/tmp/a\nb").error.key, "rt.err.controlChars");
assert.equal(validateFieldByKey("network.netrc_enabled", true).ok, true);
assert.equal(validateFieldByKey("network.netrc_enabled", "false").ok, true);
assert.equal(validateFieldByKey("network.netrc_enabled", "yes").error.key, "rt.err.invalidBool");
assert.equal(validateFieldByKey("network.netrc_path", "").ok, true);
assert.equal(validateFieldByKey("network.netrc_path", "/etc/kakera/.netrc").ok, true);
assert.equal(validateFieldByKey("network.netrc_path", "   ").error.key, "rt.err.whitespaceOnly");
assert.equal(validateFieldByKey("network.netrc_path", "/tmp/a\x00b").error.key, "rt.err.controlChars");

assert.equal(validateFieldByKey("streaming.dash_enabled", true).ok, true);
assert.equal(validateFieldByKey("streaming.dash_enabled", "maybe").error.key, "rt.err.invalidBool");
for (const mode of ["default", "all", "video_only"]) {
  assert.equal(validateFieldByKey("streaming.track_selection", mode).ok, true);
}
assert.equal(validateFieldByKey("streaming.track_selection", "audio_only").error.key, "rt.err.invalidEnum");

assert.deepEqual(Array.from(validateFieldByKey("streaming.audio_languages", "en\nja\n").value), ["en", "ja"]);
assert.equal(validateFieldByKey("streaming.audio_languages", Array(65).fill("en").join("\n")).error.key, "rt.err.tooManyItems");
assert.equal(validateFieldByKey("streaming.audio_languages", "a".repeat(65)).error.key, "rt.err.itemTooLong");
assert.equal(validateFieldByKey("streaming.audio_languages", "en\tja").error.key, "rt.err.controlChars");
assert.deepEqual(Array.from(validateFieldByKey("streaming.subtitle_languages", "zh-CN\n*").value), ["zh-CN", "*"]);
assert.equal(validateFieldByKey("streaming.subtitle_languages", Array(65).fill("zh").join("\n")).error.key, "rt.err.tooManyItems");
assert.equal(validateFieldByKey("streaming.subtitle_languages", "z".repeat(65)).error.key, "rt.err.itemTooLong");

assert.equal(validateFieldByKey("streaming.hls_live_max_duration", "0s").ok, true);
assert.equal(validateFieldByKey("streaming.hls_live_max_duration", "2h30m").ok, true);
assert.equal(validateFieldByKey("streaming.hls_live_max_duration", "-1s").error.key, "rt.err.invalidNonNegDuration");
assert.equal(validateFieldByKey("streaming.hls_live_max_duration", "10s\t").error.key, "rt.err.controlChars");

assert.equal(validateFieldByKey("streaming.hls_live_max_bytes", "0").ok, true);
assert.equal(validateFieldByKey("streaming.hls_live_max_bytes", "4G").ok, true);
assert.equal(validateFieldByKey("streaming.hls_live_max_bytes", "-1").ok, false);
assert.equal(validateFieldByKey("streaming.hls_live_max_bytes", "10M\t").error.key, "rt.err.controlChars");

assert.equal(validateFieldByKey("streaming.hls_live_stall_timeout", "5s").ok, true);
assert.equal(validateFieldByKey("streaming.hls_live_stall_timeout", "60s").ok, true);
assert.equal(validateFieldByKey("streaming.hls_live_stall_timeout", "4s").error.key, "rt.err.durationBelowMin");
assert.equal(validateFieldByKey("streaming.hls_live_stall_timeout", "0s").error.key, "rt.err.invalidDuration");
assert.equal(validateFieldByKey("streaming.hls_live_stall_timeout", "60s\t").error.key, "rt.err.controlChars");

assert.equal(validateFieldByKey("streaming.hls_live_from_start", false).ok, true);
assert.equal(validateFieldByKey("streaming.hls_live_from_start", "1").error.key, "rt.err.invalidBool");

assert.equal(typeof statusMod.extractAutomationMetrics, "function");
assert.equal(statusMod.extractAutomationMetrics(statusMod.parsePrometheusText("kakera_goroutines 12\n")), null);

const autoPromText = [
  "# HELP kakera_automation_watch_dirs_active active dirs",
  "kakera_automation_watch_dirs_active 2",
  "kakera_automation_watch_scans_total 19",
  'kakera_automation_watch_files_total{result="enqueued"} 7',
  'kakera_automation_watch_files_total{result="duplicate"} 3',
  'kakera_automation_watch_files_total{result="error"} 1',
  "kakera_automation_rss_feeds_active 4",
  "kakera_automation_rss_rules_active 6",
  'kakera_automation_rss_polls_total{result="ok"} 10',
  'kakera_automation_rss_polls_total{result="not_modified"} 5',
  'kakera_automation_rss_polls_total{result="error"} 2',
  'kakera_automation_rss_items_total{result="seeded"} 20',
  'kakera_automation_rss_items_total{result="enqueued"} 8',
  'kakera_automation_rss_items_total{result="duplicate"} 4',
  'kakera_automation_rss_items_total{result="episode_dup"} 3',
  'kakera_automation_rss_items_total{result="filtered"} 15',
  'kakera_automation_rss_items_total{result="error"} 1',
].join("\n");

const parsedAuto = statusMod.extractAutomationMetrics(statusMod.parsePrometheusText(autoPromText));
assert.ok(parsedAuto !== null, "extractAutomationMetrics must parse all 7 automation metric families");
assert.equal(parsedAuto.watchDirsActive, 2);
assert.equal(parsedAuto.watchScansTotal, 19);
assert.equal(parsedAuto.watchFiles.enqueued, 7);
assert.equal(parsedAuto.watchFiles.duplicate, 3);
assert.equal(parsedAuto.watchFiles.error, 1);
assert.equal(parsedAuto.watchFiles.total, 11);
assert.equal(parsedAuto.rssFeedsActive, 4);
assert.equal(parsedAuto.rssRulesActive, 6);
assert.equal(parsedAuto.rssPolls.ok, 10);
assert.equal(parsedAuto.rssPolls.notModified, 5);
assert.equal(parsedAuto.rssPolls.error, 2);
assert.equal(parsedAuto.rssPolls.total, 17);
assert.equal(parsedAuto.rssItems.seeded, 20);
assert.equal(parsedAuto.rssItems.enqueued, 8);
assert.equal(parsedAuto.rssItems.duplicate, 4);
assert.equal(parsedAuto.rssItems.episodeDup, 3);
assert.equal(parsedAuto.rssItems.filtered, 15);
assert.equal(parsedAuto.rssItems.error, 1);
assert.equal(parsedAuto.rssItems.total, 51);

const autoMod = sandbox.kakeraAutomation;
assert.ok(autoMod && typeof autoMod.create === "function", "kakeraAutomation must expose create()");
assert.deepEqual(Array.from(autoMod.SUBTABS), ["watch", "feeds", "rules", "activity"]);
assert.equal(autoMod.classifyApiError({ status: 501, code: "not_configured" }), "not_configured");
assert.equal(autoMod.classifyApiError({ status: 401, code: "unauthorized" }), "unauthorized");
assert.equal(autoMod.classifyApiError({ status: 500, message: "boom" }), "error");

assert.equal(autoMod.parseByteSize("500M").bytes, 500 * 1024 * 1024);
assert.equal(autoMod.parseByteSize("2G").bytes, 2 * 1024 * 1024 * 1024);
assert.equal(autoMod.parseByteSize("").bytes, 0);
assert.equal(autoMod.parseByteSize("-5M").ok, false);
assert.equal(autoMod.parseDurationMs("15m").ok, true);
assert.equal(autoMod.parseDurationMs("-5m").ok, false);

const hdrOk = autoMod.parseHeadersText("X-Client: Kakera\nReferer: https://pt.example");
assert.equal(hdrOk.ok, true);
assert.equal(hdrOk.count, 2);
assert.equal(hdrOk.headers["X-Client"], "Kakera");
assert.equal(autoMod.parseHeadersText("Bad Header: v").ok, false);

const feedCreateOk = autoMod.validateFeedForm({
  mode: "create",
  name: "PT Feed",
  url: "https://pt.example/rss?passkey=abc",
  pollInterval: "15m",
  cookie: "uid=1; pass=2",
  headersText: "X-Custom: ok",
  userAgent: "Kakera/1.0",
  defaultCategory: "anime",
  defaultTagsText: "1080p, pt",
  backfill: false,
  enabled: true,
});
assert.equal(feedCreateOk.ok, true);
assert.equal(feedCreateOk.payload.poll_interval, "15m");
assert.deepEqual(Array.from(feedCreateOk.payload.default_tags), ["1080p", "pt"]);

// Edit omitting unchanged redacted URL must NOT overwrite URL or secrets.
const feedEditPreserve = autoMod.validateFeedForm({
  mode: "edit",
  original: {
    name: "PT Feed",
    url: "https://pt.example/rss?passkey=[REDACTED]",
    poll_interval: "15m",
    has_cookie: true,
    headers: { Authorization: "[REDACTED]" },
    user_agent: "",
    default_category: "",
    default_tags: [],
    backfill: false,
    enabled: true,
  },
  name: "PT Feed Renamed",
  url: "https://pt.example/rss?passkey=[REDACTED]",
  pollInterval: "15m",
  cookie: "",
  clearCookie: false,
  headersText: "",
  clearHeaders: false,
  userAgent: "",
  defaultCategory: "",
  defaultTagsText: "",
  backfill: false,
  enabled: true,
});
assert.equal(feedEditPreserve.ok, true);
assert.equal(feedEditPreserve.payload.name, "PT Feed Renamed");
assert.equal(feedEditPreserve.payload.url, undefined);
assert.equal(feedEditPreserve.payload.cookie, undefined);
assert.equal(feedEditPreserve.payload.clear_cookie, undefined);

// Modified URL containing [REDACTED] must be rejected.
assert.equal(
  autoMod.validateFeedForm({
    mode: "create",
    name: "Bad",
    url: "https://pt.example/rss?passkey=[REDACTED]",
  }).ok,
  false
);
// Mutually exclusive cookie + clear_cookie must be rejected.
assert.equal(
  autoMod.validateFeedForm({
    mode: "edit",
    original: { name: "A", url: "https://pt.example/rss", has_cookie: true, enabled: true },
    name: "A",
    url: "https://pt.example/rss",
    cookie: "a=1",
    clearCookie: true,
    enabled: true,
  }).ok,
  false
);

// Rule validation: draft without name allowed for dry-run; size bounds & regex limit enforced.
const draftRuleOk = autoMod.validateRuleForm(
  {
    mode: "create",
    name: "",
    enabled: true,
    priority: "50",
    includeRegex: "(?i)1080p",
    excludeRegex: "CAM",
    minSizeText: "200M",
    maxSizeText: "4G",
    episodeFilter: "S01E01-S01E24",
    smartEpisode: true,
    category: "anime",
    tagsText: "hd, sub",
    paused: false,
    stopOnMatch: true,
    maxDownloadsPerPoll: "5",
  },
  { requireName: false }
);
assert.equal(draftRuleOk.ok, true);
assert.equal(draftRuleOk.payload.priority, 50);
assert.equal(draftRuleOk.payload.smart_episode, true);
assert.equal(draftRuleOk.payload.max_downloads_per_poll, 5);

assert.equal(
  autoMod.validateRuleForm({ mode: "create", name: "R", minSizeText: "5G", maxSizeText: "1G" }).ok,
  false
);
assert.equal(
  autoMod.validateRuleForm({ mode: "create", name: "R", includeRegex: "a".repeat(1025) }).ok,
  false
);

const samplesOk = autoMod.parseSampleItemsText("Show S01E01 1080p | 1.5G\nShow S01E02 720p\n");
assert.equal(samplesOk.ok, true);
assert.equal(samplesOk.items.length, 2);
assert.equal(samplesOk.items[0].title, "Show S01E01 1080p");
assert.equal(samplesOk.items[0].size_bytes, Math.round(1.5 * 1024 * 1024 * 1024));
assert.equal(samplesOk.items[1].size_bytes, 0);

// Runtime regression tests for automation.js controller lifecycle:
// 1. Consecutive watch scans must clear scanning flag across loadWatchStatus(true) reload.
// 2. Concurrent read reloads (loadFeeds / loadRules) during in-flight mutations must not strand busy flags.
// 3. Rule Target Category uses <input list="auto-rule-category-list"> + <datalist> so auto_create_category accepts new names.
function makeFakeNode(tag) {
  const node = {
    tagName: String(tag).toUpperCase(),
    id: "",
    className: "",
    textContent: "",
    value: "",
    type: "",
    checked: false,
    disabled: false,
    attrs: Object.create(null),
    children: [],
    listeners: Object.create(null),
    classList: {
      add() {},
      remove() {},
      toggle() {},
    },
    setAttribute(k, v) {
      node.attrs[String(k)] = String(v);
      if (k === "id") node.id = String(v);
    },
    getAttribute(k) {
      return Object.prototype.hasOwnProperty.call(node.attrs, k) ? node.attrs[k] : null;
    },
    appendChild(child) {
      if (child) node.children.push(child);
      return child;
    },
    append(...items) {
      for (const it of items) node.appendChild(it);
    },
    addEventListener(ev, fn) {
      if (!node.listeners[ev]) node.listeners[ev] = [];
      node.listeners[ev].push(fn);
    },
    dispatch(ev, evtObj) {
      const list = node.listeners[ev] || [];
      const event = evtObj || { preventDefault() {}, stopPropagation() {} };
      for (const fn of list) fn(event);
    },
  };
  return node;
}

function findNode(root, pred) {
  if (!root) return null;
  if (pred(root)) return root;
  for (const ch of root.children || []) {
    const hit = findNode(ch, pred);
    if (hit) return hit;
  }
  return null;
}

function makeDeferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function runAutomationLifecycleTests() {
  sandbox.document = { createElement: makeFakeNode };

  let scanCalls = 0;
  let feedRefreshDeferred = null;
  let feedCreateDeferred = null;
  let ruleCreateDeferred = null;
  let resetEpDeferred = null;
  let lastCreatedRuleBody = null;

  const fakeApi = {
    state: { capabilities: { apiV2: true, hasCategories: true, hasRuntimeConfig: true } },
    t(_k, _p, fb) {
      return fb || "";
    },
    showToast() {},
    formatErrorDetail(err) {
      return String(err && err.message ? err.message : "");
    },
    formatBytes(n) {
      return String(n || 0) + " B";
    },
    formatTimestamp(ts) {
      return ts || "--";
    },
    confirm() {
      return Promise.resolve(true);
    },
    taxonomy: {
      hasCategories: () => true,
      getCategories: () => [{ name: "anime" }, { name: "movies" }],
      subscribe: () => () => {},
    },
    apiFetch(url, init) {
      const method = (init && init.method) || "GET";
      if (url === "/api/v2/watch/status") {
        return Promise.resolve({
          enabled: true,
          watch_enabled: true,
          active_dirs: 1,
          scans_total: scanCalls,
          dirs: [{ id: "inbox", path: "/watch/inbox", enabled: true }],
        });
      }
      if (url.startsWith("/api/v2/watch/history")) {
        return Promise.resolve({ total: 0, limit: 25, offset: 0, items: [] });
      }
      if (url === "/api/v2/watch/scan" && method === "POST") {
        scanCalls++;
        return Promise.resolve({ dirs_scanned: 1, files_seen: 1, tasks_enqueued: 1, files_error: 0 });
      }
      if (url === "/api/v2/rss/feeds" && method === "GET") {
        return Promise.resolve({
          items: [{ id: "f1", name: "Feed 1", url: "https://pt.example/rss", enabled: true }],
        });
      }
      if (url === "/api/v2/rss/feeds/f1/refresh" && method === "POST") {
        feedRefreshDeferred = makeDeferred();
        return feedRefreshDeferred.promise;
      }
      if (url === "/api/v2/rss/feeds" && method === "POST") {
        feedCreateDeferred = makeDeferred();
        return feedCreateDeferred.promise;
      }
      if (url === "/api/v2/rss/rules" && method === "GET") {
        return Promise.resolve({
          items: [{ id: "r1", name: "Rule 1", enabled: true, priority: 100 }],
        });
      }
      if (url === "/api/v2/rss/rules" && method === "POST") {
        lastCreatedRuleBody = init && init.body;
        ruleCreateDeferred = makeDeferred();
        return ruleCreateDeferred.promise;
      }
      if (url === "/api/v2/rss/rules/r1/episodes" && method === "DELETE") {
        resetEpDeferred = makeDeferred();
        return resetEpDeferred.promise;
      }
      return Promise.resolve({});
    },
  };

  let tree = null;
  const inst = autoMod.create({
    kakera: fakeApi,
    isActive: () => true,
    requestRender: () => {
      tree = inst.renderSection();
    },
  });

  // 1. Consecutive watch scans must not deadlock on watchSeq increment from loadWatchStatus(true).
  inst.onActivate(true);
  await new Promise((r) => setImmediate(r));
  tree = inst.renderSection();
  const scanBtn1 = findNode(tree, (n) => n.getAttribute("data-auto-watch-scan-all") === "true");
  assert.ok(scanBtn1, "Scan All button must render");
  assert.equal(scanBtn1.disabled, false);
  scanBtn1.dispatch("click");
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  assert.equal(scanCalls, 1, "first watch scan must complete");
  const scanBtn2 = findNode(tree, (n) => n.getAttribute("data-auto-watch-scan-all") === "true");
  assert.equal(scanBtn2.disabled, false, "Scan All button must re-enable after loadWatchStatus reload");
  scanBtn2.dispatch("click");
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  assert.equal(scanCalls, 2, "second consecutive watch scan must execute");

  // 2. Concurrent loadFeeds(true) during refreshSingleFeed & submitFeedForm must not strand busy flags.
  inst.selectTab("feeds");
  await new Promise((r) => setImmediate(r));
  const refBtn = findNode(tree, (n) => n.getAttribute("data-auto-feed-refresh") === "f1");
  assert.ok(refBtn && refBtn.disabled === false);
  refBtn.dispatch("click");
  assert.ok(feedRefreshDeferred, "single feed refresh request should be in flight");
  inst.refreshCurrentTab(true); // concurrent loadFeeds(true) increments feedsSeq
  await new Promise((r) => setImmediate(r));
  feedRefreshDeferred.resolve({ feed_id: "f1", items_fetched: 3, items_enqueued: 1 });
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  const refBtnAfter = findNode(tree, (n) => n.getAttribute("data-auto-feed-refresh") === "f1");
  assert.equal(refBtnAfter.disabled, false, "refreshSingleFeed must clear refreshingId despite concurrent loadFeeds");

  const newFeedBtn = findNode(tree, (n) => n.getAttribute("data-auto-feed-new") === "true");
  newFeedBtn.dispatch("click");
  const feedForm = findNode(tree, (n) => n.getAttribute("data-auto-feed-form") === "create");
  const feedNameInp = findNode(feedForm, (n) => n.getAttribute("data-auto-feed-name") === "true");
  const feedUrlInp = findNode(feedForm, (n) => n.getAttribute("data-auto-feed-url") === "true");
  feedNameInp.value = "Second Feed";
  feedNameInp.dispatch("input");
  feedUrlInp.value = "https://pt.example/rss2";
  feedUrlInp.dispatch("input");
  feedForm.dispatch("submit");
  assert.ok(feedCreateDeferred, "feed create request should be in flight");
  inst.refreshCurrentTab(true); // concurrent loadFeeds(true)
  await new Promise((r) => setImmediate(r));
  feedCreateDeferred.resolve({ id: "f2", name: "Second Feed", url: "https://pt.example/rss2", enabled: true });
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  const newFeedBtnAfter = findNode(tree, (n) => n.getAttribute("data-auto-feed-new") === "true");
  assert.equal(newFeedBtnAfter.disabled, false, "submitFeedForm must clear mutating despite concurrent loadFeeds");

  // 3. Rule Target Category combobox (<input list> + <datalist>) + concurrent loadRules during create & resetEpisodes.
  inst.selectTab("rules");
  await new Promise((r) => setImmediate(r));
  const newRuleBtn = findNode(tree, (n) => n.getAttribute("data-auto-rule-new") === "true");
  newRuleBtn.dispatch("click");
  const ruleForm = findNode(tree, (n) => n.getAttribute("data-auto-rule-form") === "create");
  const catInp = findNode(ruleForm, (n) => n.getAttribute("data-auto-rule-category") === "true");
  assert.equal(catInp.tagName, "INPUT", "#auto-rule-category must be an <input> to allow typing new categories");
  assert.equal(catInp.getAttribute("list"), "auto-rule-category-list");
  const catList = findNode(ruleForm, (n) => n.tagName === "DATALIST" && n.id === "auto-rule-category-list");
  assert.ok(catList, "rule category datalist must exist");
  assert.deepEqual(
    catList.children.map((o) => o.value),
    ["anime", "movies"]
  );

  const ruleNameInp = findNode(ruleForm, (n) => n.getAttribute("data-auto-rule-name") === "true");
  const autoCreateCb = findNode(ruleForm, (n) => n.getAttribute("data-auto-rule-auto-create-cat") === "true");
  ruleNameInp.value = "Seasonal Rule";
  ruleNameInp.dispatch("input");
  catInp.value = "anime/winter-2026";
  catInp.dispatch("input");
  autoCreateCb.checked = true;
  autoCreateCb.dispatch("change");
  ruleForm.dispatch("submit");
  assert.ok(ruleCreateDeferred, "rule create request should be in flight");
  assert.equal(lastCreatedRuleBody.category, "anime/winter-2026");
  assert.equal(lastCreatedRuleBody.auto_create_category, true);
  inst.refreshCurrentTab(true); // concurrent loadRules(true) increments rulesSeq
  await new Promise((r) => setImmediate(r));
  ruleCreateDeferred.resolve({ id: "r2", name: "Seasonal Rule", enabled: true, priority: 100 });
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  const newRuleBtnAfter = findNode(tree, (n) => n.getAttribute("data-auto-rule-new") === "true");
  assert.equal(newRuleBtnAfter.disabled, false, "submitRuleForm must clear mutating despite concurrent loadRules");

  const resetBtn = findNode(tree, (n) => n.getAttribute("data-auto-rule-reset-ep") === "r1");
  assert.ok(resetBtn && resetBtn.disabled === false);
  resetBtn.dispatch("click");
  await new Promise((r) => setImmediate(r)); // confirm resolves
  assert.ok(resetEpDeferred, "reset episodes request should be in flight");
  inst.refreshCurrentTab(true); // concurrent loadRules(true)
  await new Promise((r) => setImmediate(r));
  resetEpDeferred.resolve({ rule_id: "r1", deleted: 3 });
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  const resetBtnAfter = findNode(tree, (n) => n.getAttribute("data-auto-rule-reset-ep") === "r1");
  assert.equal(resetBtnAfter.disabled, false, "confirmAndResetEpisodes must clear mutating despite concurrent loadRules");

  // 4. Session reset during in-flight mutation clears state and ignores stale completion.
  resetEpDeferred = null;
  resetBtnAfter.dispatch("click");
  await new Promise((r) => setImmediate(r));
  assert.ok(resetEpDeferred, "second reset request should be in flight");
  inst.onSessionReset();
  resetEpDeferred.reject(new Error("stale failure"));
  await new Promise((r) => setImmediate(r));
}

runAutomationLifecycleTests().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
