package main

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/config"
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

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, nodePath, "-", assetsDir)
	cmd.Stdin = strings.NewReader(webuiJSValidatorsNodeHarness)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("node validator test failed: %v (ctxErr=%v)\nstdout:\n%s\nstderr:\n%s", err, ctx.Err(), outBuf.String(), errBuf.String())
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

for (const rel of [
  "js/config-validators.js",
  "js/task-options.js",
  "js/config-widgets.js",
  "js/config-panel.js",
  "js/automation-relocate.js",
  "js/automation.js",
  "js/settings.js",
  "js/status.js",
]) {
  const full = path.join(assetsDir, rel);
  vm.runInContext(fs.readFileSync(full, "utf8"), ctx, { filename: rel });
}

const V = sandbox.kakeraConfigValidators;
const TOpt = sandbox.kakeraTaskOptions;
const statusMod = modules.get("status");

assert.equal(typeof V.validateProxyUrl, "function");
assert.equal(typeof V.validateProxyOverride, "function");
assert.equal(typeof V.validateSeedTime, "function");
assert.equal(typeof V.validateFileSelection, "function");
assert.equal(typeof V.validateChecksum, "function");
assert.equal(typeof V.validateHeadersText, "function");
assert.equal(typeof V.validateProxyRules, "function");
assert.equal(typeof V.validateCompatPathPrefix, "function");
assert.equal(typeof V.validateCompatPrefixesDisjoint, "function");
assert.equal(typeof V.isLoopbackListenAddr, "function");
assert.equal(typeof statusMod.parsePrometheusLine, "function");
assert.equal(typeof statusMod.parsePrometheusText, "function");

// 1. Unified fail-closed proxy URL validator (malformed percent-encoding + redacted rejection + valid URLs).
for (const bad of [
  "http://%5BREDACTED%5D%ZZ@127.0.0.1:8080",
  "https://%5Bredacted%5D%ZZ:pass@127.0.0.1:8080",
  "socks5://user:%ZZ@127.0.0.1:1080",
  "socks5h://%E0%A4%A@127.0.0.1:1080",
]) {
  const res = V.validateProxyUrl(bad);
  assert.equal(res.ok, false, "must reject malformed percent-encoding: " + bad);
  assert.equal(res.error && res.error.key, "cfg.err.invalidProxyUrl", "wrong error key for " + bad);
}

for (const redacted of [
  "http://[REDACTED]:pass@127.0.0.1:8080",
  "http://%5BREDACTED%5D:pass@127.0.0.1:8080",
  "socks5://user:%2A%2A%2A@127.0.0.1:1080",
]) {
  const res = V.validateProxyUrl(redacted);
  assert.equal(res.ok, false, "must reject redacted userinfo: " + redacted);
  assert.equal(res.error && res.error.key, "cfg.err.redactedNotAllowed");
}

for (const valid of [
  "http://127.0.0.1:8080",
  "https://user:p%40ss@proxy.example.com:8443",
  "socks5://[::1]:1080",
  "socks5h://user:pass@127.0.0.1:1080",
]) {
  const res = V.validateProxyUrl(valid);
  assert.equal(res.ok, true, "must accept valid proxy URL: " + valid);
}

// 2. Proxy override (exact lowercase "direct" or proxy URL; rejects "DIRECT", whitespace padding, [REDACTED], and paths).
assert.equal(V.validateProxyOverride("direct").ok, true);
assert.equal(V.validateProxyOverride("DIRECT").ok, false);
assert.equal(V.validateProxyOverride(" direct ").ok, false);
assert.equal(V.validateProxyOverride("http://127.0.0.1:7890").ok, true);
assert.equal(V.validateProxyOverride("http://[REDACTED]@127.0.0.1:7890").error.key, "cfg.err.redactedNotAllowed");
assert.equal(V.validateProxyOverride("http://127.0.0.1:7890/path").ok, false);
assert.equal(V.validateProxyOverride("ftp://127.0.0.1:21").ok, false);

// 3. Seed time ("unlimited", "0s", Go duration; rejects bare integer & negative).
for (const ok of ["unlimited", "0s", "60m", "2h30m"]) {
  assert.equal(V.validateSeedTime(ok).ok, true, "validateSeedTime should accept " + ok);
}
for (const bad of ["", "60", "-1m", "invalid"]) {
  assert.equal(V.validateSeedTime(bad).ok, false, "validateSeedTime must reject " + bad);
}

// 4. 0-based file selection ([0, 1048575]).
for (const ok of ["0", "0,1,2-4", "0-1048575"]) {
  assert.equal(V.validateFileSelection(ok).ok, true, "validateFileSelection should accept " + ok);
}
for (const bad of ["", "-1", "4-2", "1048576", "0,,2", "abc"]) {
  assert.equal(V.validateFileSelection(bad).ok, false, "validateFileSelection must reject " + bad);
}

// 5. Checksum validation.
assert.equal(V.validateChecksum("md5=" + "a".repeat(32)).ok, true);
assert.equal(V.validateChecksum("sha-256=" + "0123456789abcdef".repeat(4)).ok, true);
assert.equal(V.validateChecksum("sha-256=short").ok, false);
assert.equal(V.validateChecksum("unknown=" + "a".repeat(32)).ok, false);

// 6. Comma-safe HTTP headers with single-unambiguous [REDACTED] preservation.
const hdrRes = V.validateHeadersText("Accept: text/html, application/xhtml+xml\nAuthorization: [REDACTED]", {
  serverHeaders: ["Authorization: [REDACTED]"],
  allowRedactedPreserve: true,
});
assert.equal(hdrRes.ok, true);
assert.deepEqual(Array.from(hdrRes.value), ["Accept: text/html, application/xhtml+xml", "Authorization: [REDACTED]"]);
assert.equal(
  V.validateHeadersText("Authorization: [REDACTED]\nAuthorization: [REDACTED]", {
    serverHeaders: ["Authorization: [REDACTED]"],
    allowRedactedPreserve: true,
  }).error.key,
  "cfg.err.redactedNotAllowed"
);
assert.equal(
  V.validateHeadersText("X-New: [REDACTED]", {
    serverHeaders: ["Authorization: [REDACTED]"],
    allowRedactedPreserve: true,
  }).error.key,
  "cfg.err.redactedNotAllowed"
);

// 7. Structured proxy.rules validator & credential preservation.
const proxyDraft = V.toProxyRulesDraft([
  { kind: "domain_suffix", pattern: "example.com", action: "proxy", proxy_url: "http://[REDACTED]@127.0.0.1:7890" },
  { kind: "default", pattern: "", action: "direct", proxy_url: "" },
]);
const proxyRes = V.validateProxyRules(proxyDraft);
assert.equal(proxyRes.ok, true);
assert.equal(proxyRes.value[0].proxy_url, "http://[REDACTED]@127.0.0.1:7890");
assert.equal(V.validateProxyRules([{ kind: "cidr", pattern: "not-a-cidr", action: "direct", proxy_url: "" }]).error.key, "cfg.err.proxyInvalidCidr");
assert.equal(V.validateProxyRules([{ kind: "default", pattern: "extra", action: "direct", proxy_url: "" }]).error.key, "cfg.err.proxyDefaultPattern");

// 8. Prometheus lexer checks.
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

// 9. Optional compat path prefixes ("" allowed, /api allowed, /kakera reserved, 3-way effective disjoint, loopback).
for (const okPrefix of ["", "/jsonrpc", "/api", "/api/v2", "/transmission/rpc", "/qb", "/tr", "/arr/qb-v2", "/dl_1/v1.0/~user", "/kakerav2", "/jsonrpc-proxy", "/" + "a".repeat(127)]) {
  const res = V.validateCompatPathPrefix(okPrefix);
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
  "/healthz",
  "/metrics",
  "/debug",
  "/debug/pprof",
  "/kakera",
  "/kakera/api/v1",
  "/KAKERA/api/v1",
  "/" + "a".repeat(128),
  "/qb\n",
  "/[REDACTED]",
]) {
  const res = V.validateCompatPathPrefix(badPrefix);
  assert.equal(res.ok, false, "validateCompatPathPrefix must reject: " + badPrefix);
}
assert.equal(V.compatEffectivePrefix("aria2", ""), "/jsonrpc");
assert.equal(V.compatEffectivePrefix("qbittorrent", ""), "/api/v2");
assert.equal(V.compatEffectivePrefix("transmission", ""), "/transmission/rpc");
assert.equal(V.compatEffectivePrefix("qbittorrent", "/qb"), "/qb");
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "", qbittorrent: "", transmission: "" }).ok, true);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "", qbittorrent: "/qb", transmission: "" }).ok, true);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "/api/v1", qbittorrent: "", transmission: "" }).ok, true);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "/jsonrpc", qbittorrent: "/qb", transmission: "/tr" }).ok, true);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "", qbittorrent: "/jsonrpc", transmission: "" }).ok, false);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "", qbittorrent: "/JSONRPC", transmission: "" }).ok, false);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "/api", qbittorrent: "", transmission: "" }).ok, false);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "/api/v2/sub", qbittorrent: "", transmission: "" }).ok, false);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "/transmission", qbittorrent: "", transmission: "" }).ok, false);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "/rpc", qbittorrent: "/rpc/qb", transmission: "/tr" }).ok, false);
assert.equal(V.validateCompatPrefixesDisjoint({ aria2: "/jsonrpc", qbittorrent: "/arr", transmission: "/arr" }).ok, false);

for (const lb of ["localhost", "LOCALHOST", "127.0.0.1", "127.0.1.5", "::1", "[::1]", "::ffff:127.0.0.1"]) {
  assert.equal(V.isLoopbackListenAddr(lb), true, "expected loopback: " + lb);
}
for (const nlb of ["", "0.0.0.0", "::", "192.168.1.10", "[127.0.0.1]", "example.com"]) {
  assert.equal(V.isLoopbackListenAddr(nlb), false, "expected non-loopback: " + nlb);
}

// 10. Compat username validation.
for (const okUser of ["", "admin", " sonarr ", "a".repeat(128)]) {
  const res = V.validateCompatUsername(okUser);
  assert.equal(res.ok, true, "validateCompatUsername should accept: " + okUser);
}
assert.equal(V.validateCompatUsername(" sonarr ").value, "sonarr");
for (const [badUser, wantKey] of [
  ["user:name", "cfg.err.compatUsernameColon"],
  [":admin", "cfg.err.compatUsernameColon"],
  ["admin:", "cfg.err.compatUsernameColon"],
  ["   ", "cfg.err.whitespaceOnly"],
  ["bad\tuser", "cfg.err.controlChars"],
  ["bad\nuser", "cfg.err.controlChars"],
  ["[REDACTED]", "cfg.err.redactedNotAllowed"],
  ["u".repeat(129), "cfg.err.tooLong"],
]) {
  const res = V.validateCompatUsername(badUser);
  assert.equal(res.ok, false, "validateCompatUsername must reject: " + badUser);
  assert.equal(res.error && res.error.key, wantKey, "wrong error key for: " + badUser);
}

// 11. Watch dirs structured validator.
const okWatch = V.validateWatchDirs([
  { id: "main-1", path: "/watch/main", tags: "pt, 1080p", patterns: ".TORRENT, .magnet" },
  { id: "anime_2", path: "/watch/anime", enabled: false, category: "anime/2026", on_success: "move", on_error: "keep", patterns: "" },
]);
assert.equal(okWatch.ok, true);
assert.equal(okWatch.value.length, 2);
assert.deepEqual(Array.from(okWatch.value[0].tags), ["pt", "1080p"]);
assert.deepEqual(Array.from(okWatch.value[0].patterns), [".torrent", ".magnet"]);
assert.equal(okWatch.value[0].on_success, "rename");
assert.equal(okWatch.value[1].enabled, false);
assert.deepEqual(Array.from(okWatch.value[1].patterns), [".torrent", ".magnet", ".urls", ".txt"]);

for (const [rows, wantKey] of [
  [[{ id: "", path: "/watch/a" }], "cfg.err.watchDirInvalidId"],
  [[{ id: "bad/id", path: "/watch/a" }], "cfg.err.watchDirInvalidId"],
  [[{ id: "..", path: "/watch/a" }], "cfg.err.watchDirInvalidId"],
  [[{ id: "dup", path: "/watch/a" }, { id: "dup", path: "/watch/b" }], "cfg.err.watchDirDuplicateId"],
  [[{ id: "a", path: "   " }], "cfg.err.watchDirEmptyPath"],
  [[{ id: "a", path: "/watch/a/" }, { id: "b", path: "/watch//a/." }], "cfg.err.watchDirDuplicatePath"],
  [[{ id: "a", path: "/watch/a", save_dir: "  " }], "cfg.err.watchDirInvalidSaveDir"],
  [[{ id: "a", path: "/watch/a", category: "movies/../x" }], "cfg.err.watchDirInvalidCategory"],
  [[{ id: "a", path: "/watch/a", tags: ["bad,tag"] }], "cfg.err.watchDirInvalidTag"],
  [[{ id: "a", path: "/watch/a", on_success: "archive" }], "cfg.err.watchDirInvalidOnSuccess"],
  [[{ id: "a", path: "/watch/a", on_error: "delete" }], "cfg.err.watchDirInvalidOnError"],
  [[{ id: "a", path: "/watch/a", patterns: "torrent" }], "cfg.err.watchDirInvalidPattern"],
  [[{ id: "a", path: "/watch/a", patterns: ".a/b" }], "cfg.err.watchDirInvalidPattern"],
]) {
  const res = V.validateWatchDirs(rows);
  assert.equal(res.ok, false, "validateWatchDirs must reject: " + JSON.stringify(rows));
  assert.equal(res.error && res.error.key, wantKey, "wrong error key for: " + JSON.stringify(rows));
}

// 12. validateField coverage for network.* & streaming.* (11 fields).
const fSpec = (key, value_kind, extra) => Object.assign({ key, value_kind, enum_values: [] }, extra || {});
assert.equal(V.validateField(fSpec("network.cookies_file", "string"), "").ok, true);
assert.equal(V.validateField(fSpec("network.cookies_file", "string"), "/etc/kakera/cookies.txt").ok, true);
assert.equal(V.validateField(fSpec("network.cookies_file", "string"), "   ").error.key, "cfg.err.whitespaceOnly");
assert.equal(V.validateField(fSpec("network.cookies_file", "string"), "/tmp/a\nb").error.key, "cfg.err.controlChars");
assert.equal(V.validateField(fSpec("network.netrc_enabled", "bool"), true).ok, true);
assert.equal(V.validateField(fSpec("network.netrc_enabled", "bool"), "false").ok, true);
assert.equal(V.validateField(fSpec("network.netrc_enabled", "bool"), "yes").error.key, "cfg.err.invalidBool");
assert.equal(V.validateField(fSpec("network.netrc_path", "string"), "").ok, true);
assert.equal(V.validateField(fSpec("network.netrc_path", "string"), "/etc/kakera/.netrc").ok, true);
assert.equal(V.validateField(fSpec("network.netrc_path", "string"), "   ").error.key, "cfg.err.whitespaceOnly");
assert.equal(V.validateField(fSpec("network.netrc_path", "string"), "/tmp/a\x00b").error.key, "cfg.err.controlChars");

assert.equal(V.validateField(fSpec("streaming.dash_enabled", "bool"), true).ok, true);
assert.equal(V.validateField(fSpec("streaming.dash_enabled", "bool"), "maybe").error.key, "cfg.err.invalidBool");
const trackSpec = fSpec("streaming.track_selection", "enum", { enum_values: ["default", "all", "video_only"] });
for (const mode of ["default", "all", "video_only"]) {
  assert.equal(V.validateField(trackSpec, mode).ok, true);
}
assert.equal(V.validateField(trackSpec, "audio_only").error.key, "cfg.err.invalidEnum");

assert.deepEqual(Array.from(V.validateField(fSpec("streaming.audio_languages", "string_slice"), "en\nja\n").value), ["en", "ja"]);
assert.equal(V.validateField(fSpec("streaming.audio_languages", "string_slice"), Array(65).fill("en").join("\n")).error.key, "cfg.err.tooManyItems");
assert.equal(V.validateField(fSpec("streaming.audio_languages", "string_slice"), "a".repeat(65)).error.key, "cfg.err.itemTooLong");
assert.equal(V.validateField(fSpec("streaming.audio_languages", "string_slice"), "en\tja").error.key, "cfg.err.controlChars");
assert.deepEqual(Array.from(V.validateField(fSpec("streaming.subtitle_languages", "string_slice"), "zh-CN\n*").value), ["zh-CN", "*"]);
assert.equal(V.validateField(fSpec("streaming.subtitle_languages", "string_slice"), Array(65).fill("zh").join("\n")).error.key, "cfg.err.tooManyItems");
assert.equal(V.validateField(fSpec("streaming.subtitle_languages", "string_slice"), "z".repeat(65)).error.key, "cfg.err.itemTooLong");

assert.equal(V.validateField(fSpec("streaming.hls_live_max_duration", "duration"), "0s").ok, true);
assert.equal(V.validateField(fSpec("streaming.hls_live_max_duration", "duration"), "2h30m").ok, true);
assert.equal(V.validateField(fSpec("streaming.hls_live_max_duration", "duration"), "-1s").error.key, "cfg.err.invalidNonNegDuration");
assert.equal(V.validateField(fSpec("streaming.hls_live_max_duration", "duration"), "10s\t").error.key, "cfg.err.controlChars");

assert.equal(V.validateField(fSpec("streaming.hls_live_max_bytes", "byte_size"), "0").ok, true);
assert.equal(V.validateField(fSpec("streaming.hls_live_max_bytes", "byte_size"), "4G").ok, true);
assert.equal(V.validateField(fSpec("streaming.hls_live_max_bytes", "byte_size"), "-1").ok, false);
assert.equal(V.validateField(fSpec("streaming.hls_live_max_bytes", "byte_size"), "10M\t").error.key, "cfg.err.controlChars");

assert.equal(V.validateField(fSpec("streaming.hls_live_stall_timeout", "duration"), "5s").ok, true);
assert.equal(V.validateField(fSpec("streaming.hls_live_stall_timeout", "duration"), "60s").ok, true);
assert.equal(V.validateField(fSpec("streaming.hls_live_stall_timeout", "duration"), "4s").error.key, "cfg.err.durationBelowMin");
assert.equal(V.validateField(fSpec("streaming.hls_live_stall_timeout", "duration"), "0s").error.key, "cfg.err.invalidDuration");
assert.equal(V.validateField(fSpec("streaming.hls_live_stall_timeout", "duration"), "60s\t").error.key, "cfg.err.controlChars");

assert.equal(V.validateField(fSpec("streaming.hls_live_from_start", "bool"), false).ok, true);
assert.equal(V.validateField(fSpec("streaming.hls_live_from_start", "bool"), "1").error.key, "cfg.err.invalidBool");

// 13. kakeraTaskOptions 26/23 keys & RFC 7396 null-clear PATCH builder.
assert.equal(TOpt.TASK_OPTION_KEYS.length, 26);
assert.equal(TOpt.CATEGORY_OPTION_KEYS.length, 23);
const patchBuild = TOpt.buildPatchPayload(
  { max_download_limit: "5M", seed_time: "60m" },
  new Map([["max_download_limit", "5M"], ["proxy_override", "direct"]]),
  new Set(["seed_time"])
);
assert.equal(patchBuild.ok, true);
assert.deepEqual(Object.assign({}, patchBuild.patch), { seed_time: null, proxy_override: "direct" });

// 14. Status automation metrics parser.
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
assert.ok(parsedAuto !== null);
assert.equal(parsedAuto.watchDirsActive, 2);
assert.equal(parsedAuto.watchScansTotal, 19);
assert.equal(parsedAuto.watchFiles.total, 11);
assert.equal(parsedAuto.rssFeedsActive, 4);
assert.equal(parsedAuto.rssRulesActive, 6);
assert.equal(parsedAuto.rssPolls.total, 17);
assert.equal(parsedAuto.rssItems.total, 51);
assert.equal(parsedAuto.relocatePresent, false);
assert.equal(parsedAuto.relocateRulesActive, null);

const autoWithRelocateText = [
  autoPromText,
  "kakera_automation_relocate_rules_active 3",
  "kakera_automation_relocate_runs_total 41",
  "kakera_automation_relocate_relocated_total 12",
  "kakera_automation_relocate_ambiguous_total 2",
  "kakera_automation_relocate_settling_total 1",
  "kakera_automation_relocate_errors_total 4",
].join("\n");
const parsedAutoWithReloc = statusMod.extractAutomationMetrics(statusMod.parsePrometheusText(autoWithRelocateText));
assert.ok(parsedAutoWithReloc !== null);
assert.equal(parsedAutoWithReloc.relocatePresent, true);
assert.equal(parsedAutoWithReloc.relocateRulesActive, 3);
assert.equal(parsedAutoWithReloc.relocateRunsTotal, 41);
assert.equal(parsedAutoWithReloc.relocate.relocated, 12);
assert.equal(parsedAutoWithReloc.relocate.ambiguous, 2);
assert.equal(parsedAutoWithReloc.relocate.settling, 1);
assert.equal(parsedAutoWithReloc.relocate.errors, 4);
assert.equal(parsedAutoWithReloc.relocate.totalOutcomes, 19);

// 15. Automation validators & /kakera/api/v1/* controller lifecycle.
const autoMod = sandbox.kakeraAutomation;
assert.ok(autoMod && typeof autoMod.create === "function", "kakeraAutomation must expose create()");
assert.deepEqual(Array.from(autoMod.SUBTABS), ["watch", "relocate", "feeds", "rules", "activity"]);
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

assert.equal(
  autoMod.validateFeedForm({ mode: "create", name: "Bad", url: "https://pt.example/rss?passkey=[REDACTED]" }).ok,
  false
);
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

assert.equal(autoMod.validateRuleForm({ mode: "create", name: "R", minSizeText: "5G", maxSizeText: "1G" }).ok, false);
assert.equal(autoMod.validateRuleForm({ mode: "create", name: "R", includeRegex: "a".repeat(1025) }).ok, false);

const samplesOk = autoMod.parseSampleItemsText("Show S01E01 1080p | 1.5G\nShow S01E02 720p\n");
assert.equal(samplesOk.ok, true);
assert.equal(samplesOk.items.length, 2);
assert.equal(samplesOk.items[0].size_bytes, Math.round(1.5 * 1024 * 1024 * 1024));
assert.equal(samplesOk.items[1].size_bytes, 0);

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
    classList: { add() {}, remove() {}, toggle() {} },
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
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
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
    state: { capabilities: { apiV1: true, hasCategories: true, hasRuntimeConfig: true } },
    t(_k, _p, fb) { return fb || ""; },
    showToast() {},
    formatErrorDetail(err) { return String(err && err.message ? err.message : ""); },
    formatBytes(n) { return String(n || 0) + " B"; },
    formatTimestamp(ts) { return ts || "--"; },
    confirm() { return Promise.resolve(true); },
    taxonomy: {
      isAvailable: () => false,
      hasCategories: () => true,
      getCategories: () => [{ name: "anime" }, { name: "movies" }],
      subscribe: () => () => {},
    },
    apiFetch(url, init) {
      const method = (init && init.method) || "GET";
      if (url === "/kakera/api/v1/watch/status") {
        return Promise.resolve({
          enabled: true,
          watch_enabled: true,
          active_dirs: 1,
          scans_total: scanCalls,
          dirs: [{ id: "inbox", path: "/watch/inbox", enabled: true }],
        });
      }
      if (url.startsWith("/kakera/api/v1/watch/history")) {
        return Promise.resolve({ total: 0, limit: 25, offset: 0, items: [] });
      }
      if (url === "/kakera/api/v1/watch/scan" && method === "POST") {
        scanCalls++;
        return Promise.resolve({ dirs_scanned: 1, files_seen: 1, tasks_enqueued: 1, files_error: 0 });
      }
      if (url === "/kakera/api/v1/rss/feeds" && method === "GET") {
        return Promise.resolve({ items: [{ id: "f1", name: "Feed 1", url: "https://pt.example/rss", enabled: true }] });
      }
      if (url === "/kakera/api/v1/rss/feeds/f1/refresh" && method === "POST") {
        feedRefreshDeferred = makeDeferred();
        return feedRefreshDeferred.promise;
      }
      if (url === "/kakera/api/v1/rss/feeds" && method === "POST") {
        feedCreateDeferred = makeDeferred();
        return feedCreateDeferred.promise;
      }
      if (url === "/kakera/api/v1/rss/rules" && method === "GET") {
        return Promise.resolve({ items: [{ id: "r1", name: "Rule 1", enabled: true, priority: 100 }] });
      }
      if (url === "/kakera/api/v1/rss/rules" && method === "POST") {
        lastCreatedRuleBody = init && init.body;
        ruleCreateDeferred = makeDeferred();
        return ruleCreateDeferred.promise;
      }
      if (url === "/kakera/api/v1/rss/rules/r1/episodes" && method === "DELETE") {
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
    requestRender: () => { tree = inst.renderSection(); },
  });

  inst.onActivate(true);
  await new Promise((r) => setImmediate(r));
  tree = inst.renderSection();
  const scanBtn1 = findNode(tree, (n) => n.getAttribute("data-auto-watch-scan-all") === "true");
  assert.ok(scanBtn1);
  assert.equal(scanBtn1.disabled, false);
  scanBtn1.dispatch("click");
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  assert.equal(scanCalls, 1);
  const scanBtn2 = findNode(tree, (n) => n.getAttribute("data-auto-watch-scan-all") === "true");
  assert.equal(scanBtn2.disabled, false);
  scanBtn2.dispatch("click");
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  assert.equal(scanCalls, 2);

  inst.selectTab("feeds");
  await new Promise((r) => setImmediate(r));
  const refBtn = findNode(tree, (n) => n.getAttribute("data-auto-feed-refresh") === "f1");
  assert.ok(refBtn && refBtn.disabled === false);
  refBtn.dispatch("click");
  assert.ok(feedRefreshDeferred);
  inst.refreshCurrentTab(true);
  await new Promise((r) => setImmediate(r));
  feedRefreshDeferred.resolve({ feed_id: "f1", items_fetched: 3, items_enqueued: 1 });
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  assert.equal(findNode(tree, (n) => n.getAttribute("data-auto-feed-refresh") === "f1").disabled, false);

  findNode(tree, (n) => n.getAttribute("data-auto-feed-new") === "true").dispatch("click");
  const feedForm = findNode(tree, (n) => n.getAttribute("data-auto-feed-form") === "create");
  const feedNameInp = findNode(feedForm, (n) => n.getAttribute("data-auto-feed-name") === "true");
  const feedUrlInp = findNode(feedForm, (n) => n.getAttribute("data-auto-feed-url") === "true");
  feedNameInp.value = "Second Feed"; feedNameInp.dispatch("input");
  feedUrlInp.value = "https://pt.example/rss2"; feedUrlInp.dispatch("input");
  feedForm.dispatch("submit");
  assert.ok(feedCreateDeferred);
  inst.refreshCurrentTab(true);
  await new Promise((r) => setImmediate(r));
  feedCreateDeferred.resolve({ id: "f2", name: "Second Feed", url: "https://pt.example/rss2", enabled: true });
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  assert.equal(findNode(tree, (n) => n.getAttribute("data-auto-feed-new") === "true").disabled, false);

  inst.selectTab("rules");
  await new Promise((r) => setImmediate(r));
  findNode(tree, (n) => n.getAttribute("data-auto-rule-new") === "true").dispatch("click");
  const ruleForm = findNode(tree, (n) => n.getAttribute("data-auto-rule-form") === "create");
  const catInp = findNode(ruleForm, (n) => n.getAttribute("data-auto-rule-category") === "true");
  assert.equal(catInp.tagName, "INPUT");
  assert.equal(catInp.getAttribute("list"), "auto-rule-category-list");
  const catList = findNode(ruleForm, (n) => n.tagName === "DATALIST" && n.id === "auto-rule-category-list");
  assert.ok(catList);
  assert.deepEqual(catList.children.map((o) => o.value), ["anime", "movies"]);

  const ruleNameInp = findNode(ruleForm, (n) => n.getAttribute("data-auto-rule-name") === "true");
  const autoCreateCb = findNode(ruleForm, (n) => n.getAttribute("data-auto-rule-auto-create-cat") === "true");
  ruleNameInp.value = "Seasonal Rule"; ruleNameInp.dispatch("input");
  catInp.value = "anime/winter-2026"; catInp.dispatch("input");
  autoCreateCb.checked = true; autoCreateCb.dispatch("change");
  ruleForm.dispatch("submit");
  assert.ok(ruleCreateDeferred);
  assert.equal(lastCreatedRuleBody.category, "anime/winter-2026");
  assert.equal(lastCreatedRuleBody.auto_create_category, true);
  inst.refreshCurrentTab(true);
  await new Promise((r) => setImmediate(r));
  ruleCreateDeferred.resolve({ id: "r2", name: "Seasonal Rule", enabled: true, priority: 100 });
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  assert.equal(findNode(tree, (n) => n.getAttribute("data-auto-rule-new") === "true").disabled, false);

  const resetBtn = findNode(tree, (n) => n.getAttribute("data-auto-rule-reset-ep") === "r1");
  resetBtn.dispatch("click");
  await new Promise((r) => setImmediate(r));
  assert.ok(resetEpDeferred);
  inst.refreshCurrentTab(true);
  await new Promise((r) => setImmediate(r));
  resetEpDeferred.resolve({ rule_id: "r1", deleted: 3 });
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  const resetBtnAfter = findNode(tree, (n) => n.getAttribute("data-auto-rule-reset-ep") === "r1");
  assert.equal(resetBtnAfter.disabled, false);

  resetEpDeferred = null;
  resetBtnAfter.dispatch("click");
  await new Promise((r) => setImmediate(r));
  assert.ok(resetEpDeferred);
  inst.onSessionReset();
  resetEpDeferred.reject(new Error("stale failure"));
  await new Promise((r) => setImmediate(r));
}

runAutomationLifecycleTests().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

func TestWebUICoreJS_ApiClientSSEAndTaxonomyNode(t *testing.T) {
	defer goleak.VerifyNone(t)

	nodePath, err := exec.LookPath("node")
	if err != nil {
		if strings.TrimSpace(os.Getenv("KAKERA_REQUIRE_NODE")) == "1" {
			t.Fatalf("KAKERA_REQUIRE_NODE=1 but node was not found in PATH: %v", err)
		}
		t.Skip("node not installed; skipping core JS runtime tests")
	}
	assetsDir, err := filepath.Abs(filepath.Join("..", "..", "internal", "entry", "webui", "assets"))
	if err != nil {
		t.Fatalf("resolve assets dir: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, nodePath, "-", assetsDir)
	cmd.Stdin = strings.NewReader(coreJSNodeVMHarness)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("node core JS test failed: %v (ctxErr=%v)\nstdout:\n%s\nstderr:\n%s", err, ctx.Err(), outBuf.String(), errBuf.String())
	}
}

const coreJSNodeVMHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

async function main() {
  const ctx = {
    console, TextEncoder, TextDecoder, URL, URLSearchParams, AbortController,
    setTimeout, clearTimeout, setInterval, clearInterval,
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
  };
  ctx.globalThis = ctx;

  const fetchCalls = [];
  let nextResp = { status: 200, ok: true, text: async () => JSON.stringify({ status: "ok" }) };
  ctx.fetch = async (url, init) => {
    fetchCalls.push({ url, init });
    return typeof nextResp === "function" ? nextResp(url, init) : nextResp;
  };

  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "api-client.js"), "utf8"), ctx);
  let unauthCount = 0;
  const client = ctx.kakeraApiClient.create({
    getSecret: () => "test-secret",
    onUnauthorized: () => { unauthCount++; },
  });

  await client.patch("/kakera/api/v1/tasks/0123456789abcdef/options", { dir: null, split: 4, undef: undefined });
  assert.equal(fetchCalls[0].url, "/kakera/api/v1/tasks/0123456789abcdef/options");
  assert.equal(fetchCalls[0].init.headers.Authorization, "Bearer test-secret");
  assert.equal(fetchCalls[0].init.body, "{\"dir\":null,\"split\":4}");

  nextResp = { status: 404, ok: false, text: async () => JSON.stringify({ code: "not_found", message: "off" }) };
  const health = await client.probeHealth();
  assert.equal(health.ok, false);
  assert.equal(health.disabled, true);
  assert.equal(fetchCalls[1].init.headers.Authorization, undefined);
  assert.equal(unauthCount, 0);

  nextResp = { status: 401, ok: false, text: async () => JSON.stringify({ code: "unauthorized", message: "denied" }) };
  await assert.rejects(() => client.getVersion(), (err) => err.isAuth && err.status === 401);
  assert.equal(unauthCount, 1);

  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "sse-client.js"), "utf8"), ctx);
  const enc = new TextEncoder();
  const chunks = [
    enc.encode(": keepalive\n\nevent: task_progress_updated\ndata: {\"task_id\":\"0000000000000001\","),
    enc.encode("\"progress\":{\"total_length\":100,\"completed_length\":50,\"uploaded_length\":0},"),
    enc.encode("\"metrics\":{\"download_speed\":1024,\"upload_speed\":0,\"connections\":2,\"num_seeders\":0}}\r\n\r\n"),
    enc.encode("event: dropped\ndata: {\"dropped\":3}\n\n"),
    enc.encode("event: global_stat_updated\ndata: {\"stat\":{\"download_speed\":1024,\"upload_speed\":0,"),
    enc.encode("\"effective_download_limit\":1048576,\"effective_upload_limit\":0,\"num_active\":1,"),
    enc.encode("\"num_waiting\":0,\"num_stopped\":0,\"num_stopped_total\":0}}\n\n"),
  ];
  let idx = 0;
  nextResp = {
    status: 200,
    ok: true,
    body: {
      getReader: () => ({
        read: async () => (idx < chunks.length ? { done: false, value: chunks[idx++] } : { done: true }),
        releaseLock: () => {},
      }),
    },
  };

  const events = [];
  const dropped = [];
  const sse = ctx.kakeraSseClient.create({
    url: "/kakera/api/v1/events",
    getSecret: () => "tok",
    onEvent: (type, payload) => events.push({ type, payload }),
    onDropped: (p) => dropped.push(p),
  });
  sse.connect();
  await new Promise((r) => setTimeout(r, 40));
  sse.disconnect();
  assert.equal(events.length, 2);
  assert.equal(events[0].payload.progress.completed_length, 50);
  assert.equal(events[1].payload.stat.effective_download_limit, 1048576);
  assert.equal(dropped[0].dropped, 3);
  assert.equal(sse.getStats().droppedTotal, 3);

  const calls = [];
  ctx.kakera = {
    t: (k, p, fb) => fb || k,
    i18nKey: (k) => k,
    formatSpeed: (n) => n + " B/s",
    state: { capabilities: { apiV1: true, hasCategories: true, hasTags: true }, tasks: [], tasksById: new Map() },
    bus: { on: () => () => {}, emit: () => {} },
    apiFetch: async (p, init) => { calls.push({ p, init }); return { id: "0000000000000001", category: "", tags: [] }; },
  };
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "taxonomy.js"), "utf8"), ctx);
  await ctx.kakera.taxonomy.setTaskCategory("0000000000000001", "", { refresh: false });
  assert.equal(calls[0].p, "/kakera/api/v1/tasks/0000000000000001/category");
  assert.equal(JSON.stringify(calls[0].init.body), "{\"category\":null}");

  const sum = ctx.kakera.taxonomy.formatCategorySummary({ name: "movies", options: { dir: "/data/movies", seed_time: "60m" } });
  assert.ok(sum.some((s) => s.includes("/data/movies")));
  assert.ok(sum.some((s) => s.includes("60m")));

  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "bt-bans.js"), "utf8"), ctx);
  assert.equal(ctx.kakeraBtBans.validateManualBanForm({ prefix: "203.0.113.10", ttl: "30m", reason: "ok" }).ok, true);
  assert.equal(ctx.kakeraBtBans.validateManualBanForm({ prefix: "203.0.113.0/24" }).ok, false);
  assert.equal(ctx.kakeraBtBans.validateManualBanForm({ prefix: "2001:db8::/64" }).ok, true);
  assert.equal(ctx.kakeraBtBans.validateManualBanForm({ prefix: "2001:db8::/48" }).ok, false);
  assert.equal(ctx.kakeraBtBans.validateManualBanForm({ prefix: "203.0.113.10", reason: "\u4e2d".repeat(43) }).ok, false);
  assert.equal(ctx.kakeraBtBans.validateManualBanForm({ prefix: "203.0.113.10", reason: "\u4e2d".repeat(42) }).ok, true);
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

func TestWebUI_ValidatorErrorFormattingNode(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, validatorErrorFormattingNodeHarness)
}

func TestWebUI_SecretRotationSkipReconnectNode(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, secretRotationSkipReconnectNodeHarness)
}

func TestWebUI_RuntimeBugfixesRegressionNode(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, runtimeBugfixesRegressionNodeHarness)
}

func TestWebUI_RealI18nAndStoppedCountRegressionNode(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, realI18nAndStoppedCountRegressionNodeHarness)
}

func TestWebUI_LocationAndPiecesRuntimeNode(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, locationAndPiecesRuntimeNodeHarness)
}

func TestWebUI_HistoricalDebtRuntimeNode(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, historicalDebtRuntimeNodeHarness)
}

func TestWebUI_DrawerHardeningAndApiClient403Node(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, drawerHardeningAndApiClient403NodeHarness)
}

func TestWebUI_RelocateConfigValidatorsAndWidgetNode(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, relocateConfigValidatorsAndWidgetNodeHarness)
}

func TestWebUI_RelocateAutomationSubtabAndApiClientNode(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, relocateAutomationSubtabAndApiClientNodeHarness)
}

func TestWebUI_SplitPaneAndScrollPreservationNode(t *testing.T) {
	defer goleak.VerifyNone(t)
	runWebUINodeHarness(t, splitPaneAndScrollPreservationNodeHarness)
}

func TestWebUI_CompatPrefixPartialSyntaxAndCollisionNode(t *testing.T) {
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

	schemaDTO, err := buildConfigSchemaDTO()
	if err != nil {
		t.Fatalf("buildConfigSchemaDTO(): %v", err)
	}
	baseSnap := api.RuntimeConfigSnapshotDTO{
		Values:           buildRuntimeConfigDTO(config.DefaultConfig()),
		Sources:          map[string]string{},
		Schema:           schemaDTO,
		DBOverrides:      []string{},
		RuntimeOverrides: []string{},
		PendingFields:    []string{},
		BoundAddr:        "127.0.0.1:6800",
		ConfigFile:       "/tmp/kakera.yaml",
		HasSecret:        true,
	}
	snapJSON, err := jsonv2.Marshal(baseSnap)
	if err != nil {
		t.Fatalf("marshal base snapshot: %v", err)
	}

	snapFile := filepath.Join(t.TempDir(), "snapshot.json")
	if err := os.WriteFile(snapFile, snapJSON, 0o600); err != nil {
		t.Fatalf("write base snapshot file: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, nodePath, "-", assetsDir, snapFile)
	cmd.Stdin = strings.NewReader(compatPrefixPartialSyntaxAndCollisionNodeHarness)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("node JS harness failed: %v (ctxErr=%v)\nstdout:\n%s\nstderr:\n%s", err, ctx.Err(), outBuf.String(), errBuf.String())
	}
}

func runWebUINodeHarness(t *testing.T, script string) {
	t.Helper()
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

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, nodePath, "-", assetsDir)
	cmd.Stdin = strings.NewReader(script)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("node JS harness failed: %v (ctxErr=%v)\nstdout:\n%s\nstderr:\n%s", err, ctx.Err(), outBuf.String(), errBuf.String())
	}
}

const validatorErrorFormattingNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

function makeFakeNode(tag) {
  const attrs = new Map();
  const classSet = new Set();
  const node = {
    tagName: String(tag || "DIV").toUpperCase(),
    nodeType: 1,
    id: "",
    type: "",
    name: "",
    value: "",
    checked: false,
    disabled: false,
    hidden: false,
    open: false,
    textContent: "",
    style: (() => {
      const props = new Map();
      return {
        setProperty(k, v) { props.set(String(k), String(v)); },
        getPropertyValue(k) { return props.has(String(k)) ? props.get(String(k)) : ""; },
        removeProperty(k) { const prev = props.get(String(k)) || ""; props.delete(String(k)); return prev; },
      };
    })(),
    children: [],
    parentNode: null,
    listeners: {},
    get className() { return Array.from(classSet).join(" "); },
    set className(v) {
      classSet.clear();
      for (const tok of String(v || "").split(/\s+/)) if (tok) classSet.add(tok);
    },
    classList: {
      add(...xs) { for (const x of xs) if (x) classSet.add(x); },
      remove(...xs) { for (const x of xs) classSet.delete(x); },
      toggle(x, force) {
        if (force === undefined) { if (classSet.has(x)) classSet.delete(x); else classSet.add(x); return classSet.has(x); }
        if (force) classSet.add(x); else classSet.delete(x);
        return Boolean(force);
      },
      contains(x) { return classSet.has(x); },
    },
    setAttribute(k, v) {
      attrs.set(k, String(v));
      if (k === "id") node.id = String(v);
      if (k === "class") node.className = String(v);
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    appendChild(ch) {
      if (!ch) return ch;
      if (ch.nodeType === 11 && Array.isArray(ch.children)) {
        for (const sub of ch.children.slice()) node.appendChild(sub);
        return ch;
      }
      ch.parentNode = node;
      node.children.push(ch);
      return ch;
    },
    append(...items) { for (const it of items) node.appendChild(it); },
    replaceChildren(...items) { node.children = []; for (const it of items) node.appendChild(it); },
    addEventListener(ev, fn) { if (!node.listeners[ev]) node.listeners[ev] = []; node.listeners[ev].push(fn); },
    dispatch(ev, evtObj) {
      const list = node.listeners[ev] || [];
      const event = evtObj || { preventDefault() {}, stopPropagation() {} };
      for (const fn of list) fn(event);
    },
    focus() {},
    querySelector(sel) { return findNode(node, (n) => matchesSimpleSelector(n, sel)); },
    querySelectorAll(sel) {
      const out = [];
      walkNodes(node, (n) => { if (matchesSimpleSelector(n, sel)) out.push(n); });
      return out;
    },
  };
  return node;
}

function walkNodes(root, fn) {
  if (!root) return;
  fn(root);
  for (const ch of root.children || []) walkNodes(ch, fn);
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

function matchesSimpleSelector(n, sel) {
  if (!n || !sel) return false;
  if (sel.startsWith("#")) return n.id === sel.slice(1);
  if (sel.startsWith(".")) return n.classList && n.classList.contains(sel.slice(1));
  return n.tagName === sel.toUpperCase();
}

function collectText(root) {
  if (!root) return "";
  let s = root.textContent ? String(root.textContent) : "";
  for (const ch of root.children || []) s += " " + collectText(ch);
  return s;
}

function formatTemplate(tpl, params) {
  let out = String(tpl || "");
  if (params && typeof params === "object") {
    for (const [k, v] of Object.entries(params)) {
      out = out.replaceAll("{" + k + "}", String(v));
    }
  }
  return out;
}

async function main() {
  const registered = new Map();
  const toasts = [];
  const domById = new Map();
  const addMount = makeFakeNode("section");
  addMount.id = "add-panel";
  const detailMount = makeFakeNode("aside");
  detailMount.id = "detail-drawer-mount";
  domById.set("add-panel", addMount);
  domById.set("detail-drawer-mount", detailMount);

  const busListeners = new Map();
  const t = (key, params, fallback) => formatTemplate(fallback || key, params);

  const ctx = {
    console, TextEncoder, TextDecoder, URL, URLSearchParams,
    setTimeout, clearTimeout, setInterval, clearInterval,
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    document: {
      createElement: makeFakeNode,
      createDocumentFragment() {
        return {
          nodeType: 11,
          children: [],
          appendChild(c) { if (c) this.children.push(c); return c; },
          append(...items) { for (const it of items) this.appendChild(it); },
        };
      },
      getElementById(id) { return domById.get(id) || null; },
      addEventListener() {},
    },
  };
  ctx.globalThis = ctx;
  ctx.kakeraI18n = { t };
  ctx.kakera = {
    t,
    i18nKey: (k) => k,
    renderMessage(desc) {
      if (!desc) return "";
      if (typeof desc === "string") return desc;
      return t(desc.key || "", desc.params || null, desc.fallback || desc.key || "");
    },
    formatBytes: (n) => String(n) + " B",
    formatSpeed: (n) => String(n) + " B/s",
    formatPercent: () => "0%",
    formatETA: () => "--",
    formatDuration: (n) => String(n) + "s",
    formatTimestamp: (v) => String(v || "--"),
    formatProtocol: (p) => String(p || "http"),
    normalizeProtocol: (p) => String(p || "http"),
    formatState: (s) => String(s || "paused"),
    formatErrorKind: (k) => String(k || ""),
    formatErrorDetail: (e) => String(e && e.message ? e.message : e || ""),
    deriveTaskName: (task) => task.name || task.id,
    confirm: () => Promise.resolve(true),
    toast(msg, kind) { toasts.push({ msg: String(msg), kind }); },
    showToast(k, p, kind, fb) { toasts.push({ msg: t(k, p, fb), kind }); },
    showError(k, p, err, fb) { toasts.push({ msg: t(k, Object.assign({ message: String(err && err.message || err || "") }, p || {}), fb), kind: "err" }); },
    refreshAll: () => Promise.resolve(true),
    register(name, mod) { registered.set(name, mod); },
    registerModule(name, mod) { registered.set(name, mod); },
    state: {
      connected: true,
      apiAvailable: true,
      tasks: [],
      tasksById: new Map(),
      capabilities: { apiV1: true, hasCategories: true, hasTags: true, hasMetalink: true, hasTrackers: true, hasBT: true },
    },
    bus: {
      on(ev, fn) { if (!busListeners.has(ev)) busListeners.set(ev, []); busListeners.get(ev).push(fn); return () => {}; },
      emit(ev, payload) { for (const fn of busListeners.get(ev) || []) fn(payload); },
    },
    taxonomy: {
      isAvailable: () => false,
      hasCategories: () => true,
      hasTags: () => true,
      getCategories: () => [],
      getTags: () => [],
      getCategory: () => null,
      formatCategorySummary: () => [],
      validateCategoryName: (n) => (n ? { ok: true } : { ok: false, errorKey: "taxonomy.errEmpty", fallback: "Name required" }),
      validateTagName: (n) => (n ? { ok: true } : { ok: false, errorKey: "taxonomy.errEmpty", fallback: "Tag required" }),
      subscribe: () => () => {},
      refresh: () => Promise.resolve(),
    },
    apiFetch: async (url) => {
      if (url === "/kakera/api/v1/categories" || url === "/kakera/api/v1/tags") return { items: [] };
      if (url.endsWith("/options")) return { effective: { proxy_override: "direct", seed_time: "0s" }, overrides: {} };
      if (url === "/kakera/api/v1/tasks/0000000000000002/trackers") {
        return {
          task_id: "0000000000000002",
          trackers: [
            { tier: 0, url: "http://err-t0.example/announce", status: "not_working", num_peers: 0, num_seeds: -1, num_leeches: -1, message: "EOF", announce_success: false },
            { tier: 0, url: "http://upd-t0.example/announce", status: "updating", num_peers: 0, num_seeds: -1, num_leeches: -1, message: "", announce_success: false },
            { tier: 0, url: "http://dis-t0.example/announce", status: "disabled", num_peers: 0, num_seeds: -1, num_leeches: -1, message: "", announce_success: false },
            { tier: 1, url: "http://nc-t1.example/announce", status: "not_contacted", num_peers: 0, num_seeds: -1, num_leeches: -1, message: "", announce_success: false },
            { tier: 12, url: "http://ok-t12.example/announce", status: "working", num_peers: 5, num_seeds: 2, num_leeches: 3, message: "", announce_success: true },
            { tier: 0, url: "http://err-empty-t0.example/announce", status: "not_working", num_peers: 0, num_seeds: -1, num_leeches: -1, message: "", announce_success: false },
            { tier: 0, url: "http://ok-t0.example/announce", status: "working", num_peers: 40, num_seeds: 20, num_leeches: 20, message: "", announce_success: true },
            { tier: 5, url: "http://ok-t5.example/announce", status: "working", num_peers: 10, num_seeds: 4, num_leeches: 6, message: "", announce_success: true },
          ],
        };
      }
      if (url.startsWith("/kakera/api/v1/tasks/0000000000000002")) {
        return {
          id: "0000000000000002",
          name: "anime.mkv",
          state: "active",
          protocol: "bt",
          dir: "/downloads",
          uris: ["magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"],
          info_hash: "0123456789abcdef0123456789abcdef01234567",
          files: [],
          progress: { total_length: 1000, completed_length: 500, uploaded_length: 0 },
          metrics: { download_speed: 1024, upload_speed: 0, connections: 5, num_seeders: 2 },
        };
      }
      if (url.startsWith("/kakera/api/v1/tasks/0000000000000001")) {
        return {
          id: "0000000000000001",
          name: "sample.bin",
          state: "paused",
          protocol: "http",
          dir: "/downloads",
          uris: ["https://example.com/sample.bin"],
          files: [],
          progress: { total_length: 100, completed_length: 0, uploaded_length: 0 },
          metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0 },
        };
      }
      return {};
    },
  };

  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "config-validators.js"), "utf8"), ctx);
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "task-options.js"), "utf8"), ctx);
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "add.js"), "utf8"), ctx);
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "detail.js"), "utf8"), ctx);
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "taxonomy-panel.js"), "utf8"), ctx);

  // 1) add.js WITH kakeraTaskOptions (validateOption path)
  const addMod = registered.get("add");
  assert.ok(addMod);
  addMod.mount(ctx.kakera);
  addMod.open();
  const uriArea = findNode(addMount, (n) => n.id === "add-uris");
  const proxyInput = findNode(addMount, (n) => n.id === "add-proxy-override");
  const addForm = findNode(addMount, (n) => n.tagName === "FORM");
  assert.ok(uriArea && proxyInput && addForm);
  uriArea.value = "https://example.com/file.iso";
  uriArea.dispatch("input");
  proxyInput.value = "ftp://unsupported.proxy:21";
  proxyInput.dispatch("input");
  await addForm.dispatch("submit");
  const addErr1 = collectText(findNode(addMount, (n) => n.classList && n.classList.contains("alert")));
  assert.ok(addErr1.trim().length > 0, "expected rendered add.js error with kakeraTaskOptions");
  assert.ok(!addErr1.includes("[object Object]"), "add.js validateOption rendered [object Object]: " + addErr1);

  // 2) add.js WITHOUT kakeraTaskOptions (fallback validateProxyOverride / validateSeedTime / validateFileSelection paths)
  const savedTaskOptions = ctx.kakeraTaskOptions;
  ctx.kakeraTaskOptions = null;
  proxyInput.value = "ftp://unsupported.proxy:21";
  proxyInput.dispatch("input");
  await addForm.dispatch("submit");
  const addErrProxy = collectText(findNode(addMount, (n) => n.classList && n.classList.contains("alert")));
  assert.ok(addErrProxy.trim().length > 0 && !addErrProxy.includes("[object Object]"), "add.js fallback proxy error: " + addErrProxy);

  proxyInput.value = "";
  proxyInput.dispatch("input");
  const seedInput = findNode(addMount, (n) => n.id === "add-seed-time");
  seedInput.value = "not-a-duration";
  seedInput.dispatch("input");
  await addForm.dispatch("submit");
  const addErrSeed = collectText(findNode(addMount, (n) => n.classList && n.classList.contains("alert")));
  assert.ok(addErrSeed.trim().length > 0 && !addErrSeed.includes("[object Object]"), "add.js fallback seed_time error: " + addErrSeed);

  // Switch to torrent tab to exercise validateFileSelection fallback branch end-to-end
  const torrentTab = findNode(addMount, (n) => n.tagName === "BUTTON" && n.getAttribute("data-add-tab") === "torrent");
  assert.ok(torrentTab, "expected torrent tab button");
  torrentTab.dispatch("click");
  const selFileInput = findNode(addMount, (n) => n.id === "add-metalink-select-file");
  const torrentForm = findNode(addMount, (n) => n.tagName === "FORM");
  assert.ok(selFileInput && torrentForm, "expected #add-metalink-select-file and form on torrent tab");
  selFileInput.value = "bad-index";
  selFileInput.dispatch("input");
  await torrentForm.dispatch("submit");
  const addErrSel = collectText(findNode(addMount, (n) => n.classList && n.classList.contains("alert")));
  assert.ok(addErrSel.trim().length > 0 && !addErrSel.includes("[object Object]"), "add.js fallback select_file error: " + addErrSel);
  ctx.kakeraTaskOptions = savedTaskOptions;

  // 3) detail.js Options form validation (validateOption path)
  const detailMod = registered.get("detail");
  assert.ok(detailMod);
  detailMod.mount(ctx.kakera);
  ctx.kakera.bus.emit("detail:open", { id: "0000000000000001" });
  await new Promise((r) => setTimeout(r, 25));
  const optsTab = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.getAttribute("role") === "tab" && n.textContent.toLowerCase().includes("option"));
  assert.ok(optsTab, "expected Options tab in detail drawer");
  optsTab.dispatch("click");
  await new Promise((r) => setTimeout(r, 25));
  const detailProxyInp = findNode(detailMount, (n) => n.id === "detail-opt-proxy_override");
  const detailForm = findNode(detailMount, (n) => n.tagName === "FORM");
  assert.ok(detailProxyInp && detailForm, "expected detail options form and proxy_override input");
  toasts.length = 0;
  detailProxyInp.value = "ftp://bad.proxy:21";
  detailProxyInp.dispatch("input");
  await detailForm.dispatch("submit");
  assert.ok(toasts.length > 0, "expected detail.js validation error toast");
  assert.ok(!toasts[0].msg.includes("[object Object]"), "detail.js rendered [object Object]: " + toasts[0].msg);

  // 3b) detail.js Trackers tab pins working trackers first (sorted by tier ascending, then status rank)
  // and styles empty-message not_working rows with badge-err.
  ctx.kakera.bus.emit("detail:open", { id: "0000000000000002" });
  await new Promise((r) => setTimeout(r, 25));
  const trackersTab = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.getAttribute("data-detail-tab") === "trackers");
  assert.ok(trackersTab, "expected Trackers tab on BT task");
  trackersTab.dispatch("click");
  await new Promise((r) => setTimeout(r, 25));
  const trackersTable = findNode(detailMount, (n) => n.tagName === "TABLE" && n.classList && n.classList.contains("detail-trackers-table"));
  assert.ok(trackersTable, "expected detail-trackers-table");
  const tbody = findNode(trackersTable, (n) => n.tagName === "TBODY");
  assert.ok(tbody && tbody.children.length === 8, "expected 8 tracker rows, got " + (tbody ? tbody.children.length : 0));
  const renderedUrls = tbody.children.map((tr) => tr.children[1].textContent);
  assert.deepEqual(renderedUrls, [
    "http://ok-t0.example/announce",
    "http://ok-t5.example/announce",
    "http://ok-t12.example/announce",
    "http://upd-t0.example/announce",
    "http://nc-t1.example/announce",
    "http://err-t0.example/announce",
    "http://err-empty-t0.example/announce",
    "http://dis-t0.example/announce",
  ]);
  const emptyErrBadge = findNode(tbody.children[6], (n) => n.classList && n.classList.contains("badge"));
  assert.ok(emptyErrBadge && emptyErrBadge.classList.contains("badge-err"), "empty-message not_working tracker must render with badge-err");
  detailMod.close();

  // 4) taxonomy-panel.js Category form validation (both validateTypedOption & direct validateProxyOverride)
  let taxTree = null;
  const taxPanel = ctx.kakeraTaxonomyPanel.create({
    kakera: ctx.kakera,
    isActive: () => true,
    requestRender: () => { taxTree = taxPanel.renderSection(); },
  });
  taxPanel.onActivate(true);
  await new Promise((r) => setTimeout(r, 20));
  taxTree = taxPanel.renderSection();
  const newCatBtn = findNode(taxTree, (n) => n.getAttribute("data-tax-cat-new") === "true");
  assert.ok(newCatBtn, "expected new category button");
  newCatBtn.dispatch("click");
  taxTree = taxPanel.renderSection();

  const catName = findNode(taxTree, (n) => n.getAttribute("data-tax-cat-name") === "true");
  const catDl = findNode(taxTree, (n) => n.getAttribute("data-tax-cat-dl-limit") === "true");
  const catProxy = findNode(taxTree, (n) => n.getAttribute("data-tax-cat-proxy-override") === "true");
  const catForm = findNode(taxTree, (n) => n.tagName === "FORM");
  assert.ok(catName && catDl && catProxy && catForm);

  catName.value = "movies";
  catName.dispatch("input");
  catDl.value = "not-a-speed";
  catDl.dispatch("input");
  catForm.dispatch("submit");
  taxTree = taxPanel.renderSection();
  const taxErr1 = collectText(findNode(taxTree, (n) => n.classList && n.classList.contains("bt-bans-form-error")));
  assert.ok(taxErr1.trim().length > 0, "expected taxonomy-panel max_download_limit error");
  assert.ok(!taxErr1.includes("[object Object]"), "taxonomy-panel validateTypedOption rendered [object Object]: " + taxErr1);

  catDl.value = "";
  catDl.dispatch("input");
  catProxy.value = "ftp://bad.proxy:21";
  catProxy.dispatch("input");
  catForm.dispatch("submit");
  taxTree = taxPanel.renderSection();
  const taxErr2 = collectText(findNode(taxTree, (n) => n.classList && n.classList.contains("bt-bans-form-error")));
  assert.ok(taxErr2.trim().length > 0, "expected taxonomy-panel proxy_override error");
  assert.ok(!taxErr2.includes("[object Object]"), "taxonomy-panel validateProxyOverride rendered [object Object]: " + taxErr2);
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

const secretRotationSkipReconnectNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

function makeFakeNode(tag) {
  const attrs = new Map();
  const classSet = new Set();
  const node = {
    tagName: String(tag || "DIV").toUpperCase(),
    nodeType: 1,
    id: "",
    type: "",
    name: "",
    value: "",
    checked: false,
    disabled: false,
    hidden: false,
    open: false,
    textContent: "",
    style: (() => {
      const props = new Map();
      return {
        setProperty(k, v) { props.set(String(k), String(v)); },
        getPropertyValue(k) { return props.has(String(k)) ? props.get(String(k)) : ""; },
        removeProperty(k) { const prev = props.get(String(k)) || ""; props.delete(String(k)); return prev; },
      };
    })(),
    children: [],
    parentNode: null,
    listeners: {},
    get className() { return Array.from(classSet).join(" "); },
    set className(v) {
      classSet.clear();
      for (const tok of String(v || "").split(/\s+/)) if (tok) classSet.add(tok);
    },
    classList: {
      add(...xs) { for (const x of xs) if (x) classSet.add(x); },
      remove(...xs) { for (const x of xs) classSet.delete(x); },
      toggle(x, force) {
        if (force === undefined) { if (classSet.has(x)) classSet.delete(x); else classSet.add(x); return classSet.has(x); }
        if (force) classSet.add(x); else classSet.delete(x);
        return Boolean(force);
      },
      contains(x) { return classSet.has(x); },
    },
    setAttribute(k, v) {
      attrs.set(k, String(v));
      if (k === "id") node.id = String(v);
      if (k === "class") node.className = String(v);
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    appendChild(ch) {
      if (!ch) return ch;
      if (ch.nodeType === 11 && Array.isArray(ch.children)) {
        for (const sub of ch.children.slice()) node.appendChild(sub);
        return ch;
      }
      ch.parentNode = node;
      node.children.push(ch);
      return ch;
    },
    append(...items) { for (const it of items) node.appendChild(it); },
    replaceChildren(...items) { node.children = []; for (const it of items) node.appendChild(it); },
    removeChild(ch) { const i = node.children.indexOf(ch); if (i >= 0) node.children.splice(i, 1); },
    addEventListener(ev, fn) { if (!node.listeners[ev]) node.listeners[ev] = []; node.listeners[ev].push(fn); },
    dispatch(ev, evtObj) {
      const list = node.listeners[ev] || [];
      const event = evtObj || { preventDefault() {}, stopPropagation() {} };
      for (const fn of list) fn(event);
    },
    focus() {},
    querySelector(sel) { return findNode(node, (n) => matchesSimpleSelector(n, sel)); },
    querySelectorAll(sel) {
      const out = [];
      walkNodes(node, (n) => { if (matchesSimpleSelector(n, sel)) out.push(n); });
      return out;
    },
  };
  return node;
}

function walkNodes(root, fn) {
  if (!root) return;
  fn(root);
  for (const ch of root.children || []) walkNodes(ch, fn);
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

function matchesSimpleSelector(n, sel) {
  if (!n || !sel) return false;
  if (sel.startsWith("#")) return n.id === sel.slice(1);
  if (sel.startsWith(".")) return n.classList && n.classList.contains(sel.slice(1));
  return n.tagName === sel.toUpperCase();
}

function collectText(root) {
  if (!root) return "";
  let s = root.textContent ? String(root.textContent) : "";
  for (const ch of root.children || []) s += " " + collectText(ch);
  return s;
}

function makeSnapshot(port, secretVal, webuiEnabled) {
  return {
    version: 1,
    bound_addr: "127.0.0.1:" + port,
    capability: {
      tier1_editable: true,
      has_secret: Boolean(secretVal),
      persist_supported: true,
      config_path: "/etc/kakera/config.yaml",
    },
    schema: {
      sections: ["server", "webui"],
      fields: [
        { key: "server.listen_addr", section: "server", value_kind: "string", tier: "tier1", hot_reload: true, default: "127.0.0.1" },
        { key: "server.listen_port", section: "server", value_kind: "int", tier: "tier1", hot_reload: true, default: 6800, min: 1, max: 65535 },
        { key: "server.secret", section: "server", value_kind: "string", tier: "tier1", hot_reload: true, secret_kind: "scalar", default: "" },
        { key: "webui.enabled", section: "webui", value_kind: "bool", tier: "tier1", hot_reload: true, default: true },
      ],
    },
    values: {
      server: { listen_addr: "127.0.0.1", listen_port: port, secret: secretVal ? "[REDACTED]" : "" },
      webui: { enabled: webuiEnabled },
    },
    sources: {
      "server.listen_addr": "default",
      "server.listen_port": "yaml",
      "server.secret": secretVal ? "yaml" : "default",
      "webui.enabled": "default",
    },
    runtime_overrides: [],
  };
}

async function main() {
  const domById = new Map();
  for (const id of [
    "view-tasks", "view-settings", "view-status", "nav-tasks", "nav-settings", "nav-status",
    "version-badge", "transport-pill", "api-secret", "btn-save-secret", "btn-refresh",
    "btn-poll", "btn-theme", "locale-select", "alert-banner", "toast-container",
    "confirm-dialog-mount", "auth-dialog-mount",
  ]) {
    const el = makeFakeNode("div");
    el.id = id;
    domById.set(id, el);
  }

  let nextIntervalId = 1;
  const activeIntervals = new Set();
  const sseCalls = { connect: 0, reconnectNow: 0, disconnect: 0 };
  const fetchLog = [];
  const storageMap = new Map();

  let currentSnap = makeSnapshot(6800, "old-secret", true);
  let lastPatchBody = null;

  const ctx = {
    console, TextEncoder, TextDecoder, URL, URLSearchParams, AbortController,
    setTimeout, clearTimeout,
    setInterval(fn, ms) { const id = nextIntervalId++; activeIntervals.add(id); return id; },
    clearInterval(id) { activeIntervals.delete(id); },
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    sessionStorage: {
      getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
      setItem: (k, v) => storageMap.set(k, String(v)),
      removeItem: (k) => storageMap.delete(k),
    },
    localStorage: { getItem: () => null, setItem() {}, removeItem() {} },
    location: { protocol: "http:", hostname: "127.0.0.1", port: "6800", host: "127.0.0.1:6800" },
    window: { addEventListener() {} },
    document: {
      readyState: "complete",
      hidden: false,
      documentElement: makeFakeNode("html"),
      createElement: makeFakeNode,
      createDocumentFragment() {
        return {
          nodeType: 11,
          children: [],
          appendChild(c) { if (c) this.children.push(c); return c; },
          append(...items) { for (const it of items) this.appendChild(it); },
        };
      },
      getElementById(id) { return domById.get(id) || null; },
      querySelectorAll() { return []; },
      addEventListener() {},
    },
    fetch: async (url, init) => {
      const method = (init && init.method) || "GET";
      fetchLog.push({ method, url });
      if (url === "/kakera/api/v1/health") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ status: "ok" }) };
      }
      if (url === "/kakera/api/v1/version") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ version: "1.0.0", protocols: ["http"], features: ["sse", "runtime-config"] }) };
      }
      if (url === "/kakera/api/v1/stats") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ download_speed: 0, upload_speed: 0, effective_download_limit: 0, effective_upload_limit: 0 }) };
      }
      if (url.startsWith("/kakera/api/v1/tasks")) {
        return { status: 200, ok: true, text: async () => JSON.stringify({ total: 0, items: [] }) };
      }
      if (url === "/kakera/api/v1/config" && method === "GET") {
        return { status: 200, ok: true, text: async () => JSON.stringify(currentSnap) };
      }
      if (url === "/kakera/api/v1/config" && method === "PATCH") {
        lastPatchBody = JSON.parse(init.body);
        const nextPort = lastPatchBody.patch["server.listen_port"] ?? currentSnap.values.server.listen_port;
        const nextSec = Object.prototype.hasOwnProperty.call(lastPatchBody.patch, "server.secret")
          ? lastPatchBody.patch["server.secret"]
          : "old-secret";
        const nextWebui = Object.prototype.hasOwnProperty.call(lastPatchBody.patch, "webui.enabled")
          ? lastPatchBody.patch["webui.enabled"]
          : currentSnap.values.webui.enabled;
        currentSnap = makeSnapshot(nextPort, nextSec, nextWebui);
        return {
          status: 200,
          ok: true,
          text: async () => JSON.stringify({
            snapshot: currentSnap,
            result: { applied: Object.keys(lastPatchBody.patch), persisted: true },
          }),
        };
      }
      return { status: 200, ok: true, text: async () => "{}" };
    },
  };
  ctx.globalThis = ctx;
  ctx.kakeraI18n = {
    t: (k, p, fb) => {
      let s = fb !== undefined ? String(fb) : String(k);
      if (p) for (const [pk, pv] of Object.entries(p)) s = s.replaceAll("{" + pk + "}", String(pv));
      return s;
    },
    getLocale: () => "en",
    getSupportedLocales: () => [{ code: "en", label: "English" }],
    setLocale: async () => {},
    applyDom: () => {},
  };

  // Stub SSE client before loading app.js to count connect/reconnectNow/disconnect calls cleanly
  ctx.kakeraSseClient = {
    create(opts) {
      return {
        connect() { sseCalls.connect++; if (opts.onStateChange) opts.onStateChange("connected"); },
        reconnectNow() { sseCalls.reconnectNow++; if (opts.onStateChange) opts.onStateChange("connected"); },
        disconnect() { sseCalls.disconnect++; if (opts.onStateChange) opts.onStateChange("idle"); },
        getStats() { return { reconnects: 0, droppedTotal: 0, lastEventAt: null, lastEventType: "" }; },
      };
    },
  };

  storageMap.set("kakera_api_secret", "old-secret");
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "config-validators.js"), "utf8"), ctx);
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "api-client.js"), "utf8"), ctx);
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "app.js"), "utf8"), ctx);
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "config-widgets.js"), "utf8"), ctx);
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "config-panel.js"), "utf8"), ctx);
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "settings.js"), "utf8"), ctx);

  // Wait for initial boot() + capabilities
  await new Promise((r) => setTimeout(r, 30));
  ctx.kakera.confirm = () => Promise.resolve(true);

  // Open settings -> cfg-server so config-panel loads initial snapshot
  ctx.kakera.navigate("settings", "cfg-server");
  await new Promise((r) => setTimeout(r, 30));

  const settingsRoot = domById.get("view-settings");
  const portInp = findNode(settingsRoot, (n) => n.tagName === "INPUT" && n.getAttribute("data-cfg-input") === "server.listen_port");
  assert.ok(portInp, "expected server.listen_port input rendered in config panel");

  // Edit server.listen_port (listener move) + clear server.secret + disable webui.enabled
  portInp.value = "7890";
  portInp.dispatch("input");

  const secretClearBtn = findNode(settingsRoot, (n) => n.tagName === "BUTTON" && n.getAttribute("data-cfg-secret-clear") === "server.secret");
  assert.ok(secretClearBtn, "expected server.secret clear button");
  secretClearBtn.dispatch("click");

  ctx.kakera.navigate("settings", "cfg-webui");
  await new Promise((r) => setTimeout(r, 10));
  const webuiToggle = findNode(settingsRoot, (n) => n.tagName === "INPUT" && n.getAttribute("data-cfg-input") === "webui.enabled");
  assert.ok(webuiToggle, "expected webui.enabled toggle");
  webuiToggle.checked = false;
  webuiToggle.dispatch("change");

  // Reset counters right before saving
  fetchLog.length = 0;
  sseCalls.connect = 0;
  sseCalls.reconnectNow = 0;
  sseCalls.disconnect = 0;
  domById.get("toast-container").children = [];

  const saveBtn = findNode(settingsRoot, (n) => n.tagName === "BUTTON" && n.getAttribute("data-cfg-action") === "save");
  assert.ok(saveBtn && !saveBtn.disabled, "expected enabled Save button");
  saveBtn.dispatch("click");
  await new Promise((r) => setTimeout(r, 40));

  // Verify ONLY the PATCH /kakera/api/v1/config request fired — ZERO reconnect fetches!
  assert.deepEqual(fetchLog, [{ method: "PATCH", url: "/kakera/api/v1/config" }]);
  assert.equal(sseCalls.connect, 0, "must not connect SSE when skipReconnect is true");
  assert.equal(sseCalls.reconnectNow, 0, "must not reconnect SSE when skipReconnect is true");
  assert.equal(activeIntervals.size, 0, "must not start fallback poll timer when skipReconnect is true");
  assert.equal(ctx.kakera.state.transportMode, "paused");

  // Verify urlBanner and bannerNotice were preserved (not wiped by onSessionReset/onAuthChanged)
  const urlBanner = findNode(settingsRoot, (n) => n.classList && n.classList.contains("rt-url-hint"));
  const noticeBanner = findNode(settingsRoot, (n) => n.classList && n.classList.contains("settings-notice--warn"));
  assert.ok(urlBanner && collectText(urlBanner).includes("7890"), "expected preserved listener-moved urlBanner");
  assert.ok(noticeBanner && collectText(noticeBanner).toLowerCase().includes("webui"), "expected preserved webuiDisabled bannerNotice");

  // Verify no double secret-cleared toast (exactly 1 toast mentions secret cleared)
  const secretClearedToasts = domById.get("toast-container").children
    .map((n) => n.textContent)
    .filter((txt) => txt.toLowerCase().includes("secret cleared"));
  assert.equal(secretClearedToasts.length, 1, "expected exactly 1 secret-cleared toast, got: " + JSON.stringify(secretClearedToasts));

  // Verify abortSecretRotation({ skipReconnect: true }) skips SSE reconnect and keeps poll timer stopped
  sseCalls.reconnectNow = 0;
  sseCalls.disconnect = 0;
  ctx.kakera.beginSecretRotation();
  ctx.kakera.abortSecretRotation({ skipReconnect: true });
  assert.equal(sseCalls.reconnectNow, 0, "abortSecretRotation({ skipReconnect: true }) must not reconnect SSE");
  assert.equal(activeIntervals.size, 0, "abortSecretRotation({ skipReconnect: true }) must not start fallback poll");
  assert.equal(ctx.kakera.state.transportMode, "paused");

  // Verify abortSecretRotation() WITHOUT skipReconnect DOES reconnect SSE
  ctx.kakera.beginSecretRotation();
  ctx.kakera.abortSecretRotation();
  assert.equal(sseCalls.reconnectNow, 1, "abortSecretRotation() without skipReconnect must reconnect SSE");

  // Verify applySessionSecret("next-secret") WITHOUT skipReconnect returns a Promise that awaits reconnect
  fetchLog.length = 0;
  sseCalls.connect = 0;
  const applyPromise = ctx.kakera.applySessionSecret("next-secret");
  assert.ok(applyPromise && typeof applyPromise.then === "function", "applySessionSecret must return a Promise");
  const ok = await applyPromise;
  assert.equal(ok, true);
  assert.ok(fetchLog.some((r) => r.url === "/kakera/api/v1/health"));
  assert.ok(fetchLog.some((r) => r.url === "/kakera/api/v1/version"));
  assert.ok(fetchLog.some((r) => r.url === "/kakera/api/v1/stats"));
  assert.ok(sseCalls.connect >= 1, "normal applySessionSecret must reconnect SSE");
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

const runtimeBugfixesRegressionNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

let canvasMode = "2d";
const canvasDrawLog = [];

function makeFakeNode(tag) {
  const attrs = new Map();
  const classSet = new Set();
  const upperTag = String(tag || "DIV").toUpperCase();
  const node = {
    tagName: upperTag,
    nodeType: 1,
    id: "",
    type: "",
    name: "",
    value: "",
    placeholder: "",
    title: "",
    checked: false,
    disabled: false,
    hidden: false,
    open: false,
    textContent: "",
    style: (() => {
      const props = new Map();
      return {
        setProperty(k, v) { props.set(String(k), String(v)); },
        getPropertyValue(k) { return props.has(String(k)) ? props.get(String(k)) : ""; },
        removeProperty(k) { const prev = props.get(String(k)) || ""; props.delete(String(k)); return prev; },
      };
    })(),
    children: [],
    parentNode: null,
    listeners: {},
    showModalCalls: 0,
    closeCalls: 0,
    get className() { return Array.from(classSet).join(" "); },
    set className(v) {
      classSet.clear();
      for (const tok of String(v || "").split(/\s+/)) if (tok) classSet.add(tok);
    },
    classList: {
      add(...xs) { for (const x of xs) if (x) classSet.add(x); },
      remove(...xs) { for (const x of xs) classSet.delete(x); },
      toggle(x, force) {
        if (force === undefined) { if (classSet.has(x)) classSet.delete(x); else classSet.add(x); return classSet.has(x); }
        if (force) classSet.add(x); else classSet.delete(x);
        return Boolean(force);
      },
      contains(x) { return classSet.has(x); },
    },
    setAttribute(k, v) {
      attrs.set(k, String(v));
      if (k === "id") node.id = String(v);
      if (k === "class") node.className = String(v);
      if (k === "open") node.open = true;
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) {
      attrs.delete(k);
      if (k === "open") node.open = false;
    },
    appendChild(ch) {
      if (!ch) return ch;
      if (ch.nodeType === 11 && Array.isArray(ch.children)) {
        for (const sub of ch.children.slice()) node.appendChild(sub);
        return ch;
      }
      ch.parentNode = node;
      node.children.push(ch);
      return ch;
    },
    append(...items) { for (const it of items) node.appendChild(it); },
    replaceChildren(...items) {
      for (const old of node.children) old.parentNode = null;
      node.children = [];
      for (const it of items) node.appendChild(it);
    },
    removeChild(ch) {
      const i = node.children.indexOf(ch);
      if (i >= 0) {
        node.children.splice(i, 1);
        ch.parentNode = null;
      }
    },
    addEventListener(ev, fn) { if (!node.listeners[ev]) node.listeners[ev] = []; node.listeners[ev].push(fn); },
    dispatch(ev, evtObj) {
      const list = node.listeners[ev] || [];
      const event = evtObj || { preventDefault() {}, stopPropagation() {} };
      for (const fn of list) fn(event);
    },
    focus() {},
    querySelector(sel) { return findNode(node, (n) => matchesSimpleSelector(n, sel)); },
    querySelectorAll(sel) {
      const out = [];
      walkNodes(node, (n) => { if (matchesSimpleSelector(n, sel)) out.push(n); });
      return out;
    },
  };
  if (upperTag === "DIALOG") {
    node.showModal = () => {
      node.showModalCalls++;
      node.open = true;
    };
    node.close = () => {
      node.closeCalls++;
      node.open = false;
      node.dispatch("close");
    };
  }
  if (upperTag === "CANVAS" && canvasMode === "2d") {
    node.getContext = (kind) => {
      if (kind !== "2d") return null;
      return {
        fillStyle: "",
        fillRect(x, y, w, h) {
          canvasDrawLog.push({ fillStyle: this.fillStyle, x, y, w, h });
        },
      };
    };
    node.getBoundingClientRect = () => ({ left: 0, top: 0, width: 512, height: 128 });
  }
  return node;
}

function walkNodes(root, fn) {
  if (!root) return;
  fn(root);
  for (const ch of root.children || []) walkNodes(ch, fn);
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

function matchesSimpleSelector(n, sel) {
  if (!n || !sel) return false;
  if (sel.startsWith("#")) return n.id === sel.slice(1);
  if (sel.startsWith(".")) return n.classList && n.classList.contains(sel.slice(1));
  return n.tagName === sel.toUpperCase();
}

function collectText(root) {
  if (!root) return "";
  let s = root.textContent ? String(root.textContent) : "";
  for (const ch of root.children || []) s += " " + collectText(ch);
  return s;
}

function formatTemplate(tpl, params) {
  let out = String(tpl || "");
  if (params && typeof params === "object") {
    for (const [k, v] of Object.entries(params)) {
      out = out.replaceAll("{" + k + "}", String(v));
    }
  }
  return out;
}

const CATALOGS = {
  en: {
    "status.version": "v{version}",
    "status.completed": "Completed",
    "status.paused": "Paused",
    "status.error": "Error",
    "status.active": "Active",
    "protocol.http": "HTTP",
    "protocol.bt": "BitTorrent",
    "errorKind.timeout": "Timeout",
    "error.emptyUri": "Please enter at least one download URI.",
    "addPanel.invalidOption": "Invalid value for {key}: {message}",
    "cfg.err.invalidProxyOverride": "Invalid proxy override.",
    "detail.options.dirtyCount": "{count} unsaved change(s)",
    "detail.unsavedChanges": "Unsaved changes",
  },
  "zh-CN": {
    "status.version": "v{version}",
    "status.completed": "已完成",
    "status.paused": "已暂停",
    "status.error": "出错",
    "status.active": "进行中",
    "protocol.http": "HTTP",
    "protocol.bt": "种子下载",
    "errorKind.timeout": "连接超时",
    "error.emptyUri": "请至少输入一个下载链接。",
    "addPanel.invalidOption": "选项 {key} 的值无效：{message}",
    "cfg.err.invalidProxyOverride": "代理覆盖格式无效。",
    "detail.options.dirtyCount": "{count} 项未保存更改",
    "detail.unsavedChanges": "有未保存的更改",
  },
};

async function main() {
  const domById = new Map();
  for (const id of [
    "view-tasks", "view-settings", "view-status", "nav-tasks", "nav-settings", "nav-status",
    "version-badge", "transport-pill", "api-secret", "btn-save-secret", "btn-add-open",
    "btn-refresh", "btn-poll", "btn-theme", "locale-select", "alert-banner",
    "stat-dl-speed", "stat-ul-speed", "stat-dl-limit", "stat-ul-limit",
    "stat-active", "stat-waiting", "stat-stopped", "stat-connections",
    "api-endpoint-label", "features-label", "last-updated",
    "confirm-dialog-mount", "auth-dialog-mount", "toast-container",
    "tasks-mount", "add-panel", "detail-drawer-mount",
  ]) {
    const el = makeFakeNode("div");
    el.id = id;
    domById.set(id, el);
  }

  const storageMap = new Map();
  let currentLocale = "en";
  const localeChangeCbs = [];
  let serverVersion = "v0.1.0";
  const requiredSecret = "secret-123";
  let sseOpts = null;
  let lastOptionsPatch = null;

  // Non-lexicographic server queue order without any queue_order field.
  const serverTasks = [
    {
      id: "ffffffff00000001",
      name: "zeta.iso",
      state: "paused",
      protocol: "http",
      dir: "/downloads",
      uris: ["https://example.com/zeta.iso"],
      files: [],
      progress: { total_length: 1000, completed_length: 200, uploaded_length: 0, num_pieces: 1024, piece_length: 16384, bitfield: "ff".repeat(128) },
      metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0 },
    },
    {
      id: "0000000000000002",
      name: "alpha.mkv",
      state: "completed",
      protocol: "bt",
      dir: "/downloads",
      uris: ["magnet:?xt=urn:btih:0000000000000000000000000000000000000002"],
      files: [],
      progress: { total_length: 2000, completed_length: 2000, uploaded_length: 0 },
      metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0 },
    },
    {
      id: "aaaa000000000003",
      name: "middle.tar",
      state: "error",
      error_kind: "timeout",
      error_message: "dial timed out",
      protocol: "http",
      dir: "/downloads",
      uris: ["https://example.com/middle.tar"],
      files: [],
      progress: { total_length: 500, completed_length: 0, uploaded_length: 0 },
      metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0 },
    },
  ];

  const pushedTask = {
    id: "0000000000000000",
    name: "newly-added.bin",
    state: "paused",
    protocol: "http",
    dir: "/downloads",
    uris: ["https://example.com/newly-added.bin"],
    files: [],
    progress: { total_length: 100, completed_length: 0, uploaded_length: 0 },
    metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0 },
  };

  function translate(key, params, fallback) {
    const cat = CATALOGS[currentLocale] || CATALOGS.en;
    const raw = Object.prototype.hasOwnProperty.call(cat, key) ? cat[key] : (fallback !== undefined ? fallback : key);
    return formatTemplate(raw, params);
  }

  const ctx = {
    console, TextEncoder, TextDecoder, URL, URLSearchParams, AbortController,
    setTimeout, clearTimeout,
    setInterval() { return 1; },
    clearInterval() {},
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    sessionStorage: {
      getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
      setItem: (k, v) => storageMap.set(k, String(v)),
      removeItem: (k) => storageMap.delete(k),
    },
    localStorage: { getItem: () => null, setItem() {}, removeItem() {} },
    window: { addEventListener() {} },
    document: {
      readyState: "complete",
      hidden: false,
      documentElement: makeFakeNode("html"),
      createElement: makeFakeNode,
      createDocumentFragment() {
        return {
          nodeType: 11,
          children: [],
          appendChild(c) { if (c) this.children.push(c); return c; },
          append(...items) { for (const it of items) this.appendChild(it); },
        };
      },
      getElementById(id) {
        if (domById.has(id)) return domById.get(id);
        for (const root of domById.values()) {
          const hit = findNode(root, (n) => n.id === id);
          if (hit) return hit;
        }
        return null;
      },
      querySelectorAll() { return []; },
      addEventListener() {},
    },
    fetch: async (url, init) => {
      const method = (init && init.method) || "GET";
      const auth = (init && init.headers && init.headers.Authorization) || "";
      if (url === "/kakera/api/v1/health") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ status: "ok" }) };
      }
      if (auth !== "Bearer " + requiredSecret) {
        return { status: 401, ok: false, text: async () => JSON.stringify({ code: "unauthorized", message: "invalid secret" }) };
      }
      if (url === "/kakera/api/v1/version") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ version: serverVersion, protocols: ["http", "bt"], features: ["sse"] }) };
      }
      if (url === "/kakera/api/v1/stats") {
        return {
          status: 200,
          ok: true,
          text: async () => JSON.stringify({
            download_speed: 0,
            upload_speed: 0,
            effective_download_limit: 0,
            effective_upload_limit: 0,
            num_active: 0,
            num_waiting: 1,
            num_stopped: 2,
            num_stopped_total: 2,
          }),
        };
      }
      if (url.startsWith("/kakera/api/v1/tasks?")) {
        return { status: 200, ok: true, text: async () => JSON.stringify({ total: serverTasks.length, items: serverTasks.map((x) => Object.assign({}, x)) }) };
      }
      if (url === "/kakera/api/v1/tasks/" + pushedTask.id && method === "GET") {
        return { status: 200, ok: true, text: async () => JSON.stringify(Object.assign({}, pushedTask)) };
      }
      if (url === "/kakera/api/v1/tasks/ffffffff00000001" && method === "GET") {
        return { status: 200, ok: true, text: async () => JSON.stringify(Object.assign({}, serverTasks[0])) };
      }
      if (url === "/kakera/api/v1/tasks/ffffffff00000001/options" && method === "GET") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ effective: { split: 4, max_download_limit: "0" }, overrides: {} }) };
      }
      if (url === "/kakera/api/v1/tasks/ffffffff00000001/options" && method === "PATCH") {
        lastOptionsPatch = JSON.parse(init.body);
        return { status: 200, ok: true, text: async () => JSON.stringify({ effective: Object.assign({ split: 4 }, lastOptionsPatch), overrides: lastOptionsPatch }) };
      }
      return { status: 200, ok: true, text: async () => "{}" };
    },
  };
  ctx.globalThis = ctx;
  ctx.kakeraI18n = {
    t: translate,
    getLocale: () => currentLocale,
    getLocales: () => [{ code: "en", nativeName: "English" }, { code: "zh-CN", nativeName: "简体中文" }],
    onChange(cb) { localeChangeCbs.push(cb); },
    async setLocale(next) {
      currentLocale = next;
      for (const cb of localeChangeCbs) cb(next);
    },
    init: async () => {},
    applyDOM() {},
  };
  ctx.kakeraSseClient = {
    create(opts) {
      sseOpts = opts;
      return {
        connect() { if (opts.onStateChange) opts.onStateChange("connected", { reconnects: 0, droppedTotal: 0 }); },
        reconnectNow() { if (opts.onStateChange) opts.onStateChange("connected", { reconnects: 0, droppedTotal: 0 }); },
        disconnect() { if (opts.onStateChange) opts.onStateChange("idle", { reconnects: 0, droppedTotal: 0 }); },
        getStats() { return { reconnects: 0, droppedTotal: 0, lastEventAt: null, lastEventType: "" }; },
      };
    },
  };

  for (const rel of [
    "js/config-validators.js",
    "js/task-options.js",
    "js/api-client.js",
    "app.js",
    "js/add.js",
    "js/tasks.js",
    "js/detail.js",
  ]) {
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
  }

  // Wait for unauthenticated boot -> 401 -> #auth-dialog opened.
  await new Promise((r) => setTimeout(r, 30));

  // === Fix #2: Topbar #api-secret login dismisses #auth-dialog ===
  const authMount = domById.get("auth-dialog-mount");
  const authDialog1 = findNode(authMount, (n) => n.id === "auth-dialog");
  assert.ok(authDialog1, "expected #auth-dialog to open on initial 401");
  assert.equal(authDialog1.open, true);
  assert.equal(authDialog1.showModalCalls, 1);

  const topSecretInput = domById.get("api-secret");
  const topSaveBtn = domById.get("btn-save-secret");
  topSecretInput.value = requiredSecret;
  topSaveBtn.dispatch("click");
  await new Promise((r) => setTimeout(r, 40));

  assert.equal(authDialog1.closeCalls, 1, "applySessionSecret must call dialog.close() on #auth-dialog");
  assert.equal(authDialog1.open, false);
  assert.equal(authMount.children.length, 0, "#auth-dialog must be removed from #auth-dialog-mount");
  assert.equal(ctx.kakera.state.connected, true);

  // === Fix #1: No double-v version badge (v0.1.0, V2.3.4, 0.9.0) ===
  const versionBadge = domById.get("version-badge");
  assert.equal(versionBadge.textContent, "v0.1.0", "must strip leading v before status.version interpolation");
  serverVersion = "V2.3.4";
  await ctx.kakera.refreshCapabilities();
  assert.equal(versionBadge.textContent, "v2.3.4", "must strip leading uppercase V");
  serverVersion = "0.9.0";
  await ctx.kakera.refreshCapabilities();
  assert.equal(versionBadge.textContent, "v0.9.0", "bare semver must still render with single v");
  serverVersion = "v0.1.0";
  await ctx.kakera.refreshCapabilities();

  // Verify authDialogOpen was cleanly reset so a later 401 can reopen #auth-dialog and login dismisses it again.
  await ctx.kakera.applySessionSecret("wrong-secret", { silentToast: true });
  await new Promise((r) => setTimeout(r, 30));
  const authDialog2 = findNode(authMount, (n) => n.id === "auth-dialog");
  assert.ok(authDialog2 && authDialog2.open === true, "subsequent 401 must be able to reopen #auth-dialog");
  await ctx.kakera.applySessionSecret(requiredSecret, { silentToast: true });
  // Let SSE connected full-resync debounce (250ms) settle before testing incremental task_added upsertTask.
  await new Promise((r) => setTimeout(r, 280));
  assert.equal(authDialog2.open, false);
  assert.equal(authMount.children.length, 0);

  // === Fix #3: Queue order preserved in tasks.js & upsertTask appends via push ===
  const taskList = findNode(domById.get("tasks-mount"), (n) => n.id === "task-list");
  assert.ok(taskList, "expected #task-list");
  const renderedIds = () => taskList.children.map((c) => c.getAttribute("data-task-id")).filter(Boolean);
  assert.deepEqual(
    renderedIds(),
    ["ffffffff00000001", "0000000000000002", "aaaa000000000003"],
    "sortBy=queue must preserve exact server order without sorting by task.id"
  );

  // Emit SSE task_added with lexicographically smallest ID -> must be appended at end (push, not unshift).
  assert.ok(sseOpts && typeof sseOpts.onEvent === "function");
  sseOpts.onEvent("task_added", { task_id: pushedTask.id, protocol: "http" });
  await new Promise((r) => setTimeout(r, 170));
  assert.deepEqual(
    renderedIds(),
    ["ffffffff00000001", "0000000000000002", "aaaa000000000003", "0000000000000000"],
    "upsertTask must append newly added task at end via push()"
  );

  // Sorting by name still works and switching back to queue restores server order.
  const sortSel = findNode(domById.get("tasks-mount"), (n) => n.id === "task-sort");
  sortSel.value = "name";
  sortSel.dispatch("change");
  assert.deepEqual(
    renderedIds(),
    ["0000000000000002", "aaaa000000000003", "0000000000000000", "ffffffff00000001"]
  );
  sortSel.value = "queue";
  sortSel.dispatch("change");
  assert.deepEqual(
    renderedIds(),
    ["ffffffff00000001", "0000000000000002", "aaaa000000000003", "0000000000000000"]
  );

  // === Fix #4: Localized state / protocol / error_kind search ===
  await ctx.kakeraI18n.setLocale("zh-CN");
  const searchInp = findNode(domById.get("tasks-mount"), (n) => n.id === "task-search");
  assert.ok(searchInp, "expected #task-search");

  searchInp.value = "已完成";
  searchInp.dispatch("input");
  assert.deepEqual(renderedIds(), ["0000000000000002"], "localized zh-CN state search must match completed task");

  searchInp.value = "种子下载";
  searchInp.dispatch("input");
  assert.deepEqual(renderedIds(), ["0000000000000002"], "localized zh-CN protocol search must match BT task");

  searchInp.value = "连接超时";
  searchInp.dispatch("input");
  assert.deepEqual(renderedIds(), ["aaaa000000000003"], "localized zh-CN error_kind search must match timeout task");

  searchInp.value = "";
  searchInp.dispatch("input");
  assert.equal(renderedIds().length, 4);
  await ctx.kakeraI18n.setLocale("en");

  // === Fix #5: Detail Options Save/Discard live enable on input without re-render ===
  const detailMount = domById.get("detail-drawer-mount");
  ctx.kakera.bus.emit("detail:open", { id: "ffffffff00000001" });
  await new Promise((r) => setTimeout(r, 30));

  const optsTabBtn = findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "options");
  assert.ok(optsTabBtn, "expected options tab button");
  optsTabBtn.dispatch("click");
  await new Promise((r) => setTimeout(r, 30));

  const dlLimitInp = findNode(detailMount, (n) => n.id === "detail-opt-max_download_limit");
  const splitInp = findNode(detailMount, (n) => n.id === "detail-opt-split");
  const headerTa = findNode(detailMount, (n) => n.id === "detail-opt-header");
  const optFooter = findNode(detailMount, (n) => n.classList && n.classList.contains("detail-options-footer"));
  const optForm = findNode(detailMount, (n) => n.classList && n.classList.contains("detail-options-form"));
  assert.ok(dlLimitInp && splitInp && headerTa && optFooter && optForm);

  const footerBtns = optFooter.querySelectorAll("button");
  const discardBtn = footerBtns.find((b) => b.type === "button");
  const saveBtn = footerBtns.find((b) => b.type === "submit");
  const dirtyHint = optFooter.querySelector(".field-hint");
  assert.ok(discardBtn && saveBtn && dirtyHint);
  assert.equal(saveBtn.disabled, true, "Save Options must start disabled when clean");
  assert.equal(discardBtn.disabled, true, "Discard must start disabled when clean");
  assert.equal(dirtyHint.textContent, "");

  // Editing text, number, and textarea options updates footer in-place without replacing input nodes.
  dlLimitInp.value = "5M";
  dlLimitInp.dispatch("input");
  assert.equal(saveBtn.disabled, false, "Save Options must enable immediately on text input");
  assert.equal(discardBtn.disabled, false, "Discard must enable immediately on text input");
  assert.equal(dirtyHint.textContent, "1 unsaved change(s)");
  assert.strictEqual(findNode(detailMount, (n) => n.id === "detail-opt-max_download_limit"), dlLimitInp, "must not re-render input DOM node");
  assert.ok(collectText(detailMount).includes("Unsaved changes"), "header unsaved badge must appear live");

  splitInp.value = "8";
  splitInp.dispatch("input");
  headerTa.value = "X-Custom: 1";
  headerTa.dispatch("input");
  assert.equal(dirtyHint.textContent, "3 unsaved change(s)");
  assert.strictEqual(findNode(detailMount, (n) => n.id === "detail-opt-split"), splitInp);
  assert.strictEqual(findNode(detailMount, (n) => n.id === "detail-opt-header"), headerTa);

  // Reverting all edits back to original disables Save/Discard cleanly.
  dlLimitInp.value = ""; dlLimitInp.dispatch("input");
  splitInp.value = ""; splitInp.dispatch("input");
  headerTa.value = ""; headerTa.dispatch("input");
  assert.equal(saveBtn.disabled, true, "Save Options must disable again when reverted to clean");
  assert.equal(discardBtn.disabled, true);
  assert.equal(dirtyHint.textContent, "");
  assert.ok(!collectText(detailMount).includes("Unsaved changes"), "header unsaved badge must clear when clean");

  // Re-edit and submit PATCH /kakera/api/v1/tasks/{id}/options.
  dlLimitInp.value = "10M";
  dlLimitInp.dispatch("input");
  assert.equal(saveBtn.disabled, false);
  await optForm.dispatch("submit");
  await new Promise((r) => setTimeout(r, 30));
  assert.deepEqual(lastOptionsPatch, { max_download_limit: "10M" });

  // === Fix #6: >512 pieces canvas declares ctx without ReferenceError ===
  canvasDrawLog.length = 0;
  canvasMode = "2d";
  const piecesTabBtn = findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "pieces");
  assert.ok(piecesTabBtn, "expected pieces tab button");
  piecesTabBtn.dispatch("click");
  await new Promise((r) => setTimeout(r, 30));
  const pieceCanvas = findNode(detailMount, (n) => n.tagName === "CANVAS" && n.classList.contains("piece-canvas"));
  assert.ok(pieceCanvas, "expected piece canvas for >512 pieces");
  assert.ok(canvasDrawLog.length > 0, "expected 2D ctx.fillRect calls to draw pieces");

  // Also verify graceful no-op when canvas.getContext is unavailable.
  canvasMode = "none";
  ctx.kakera.bus.emit("detail:open", { id: "ffffffff00000001" });
  await new Promise((r) => setTimeout(r, 20));
  const piecesTabBtn2 = findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "pieces");
  piecesTabBtn2.dispatch("click");
  await new Promise((r) => setTimeout(r, 20));
  assert.ok(findNode(detailMount, (n) => n.tagName === "CANVAS"), "canvas branch must not throw when getContext is missing");
  canvasMode = "2d";

  // === Fix #7b: navigate() emits view:changed & auto-closes Detail Drawer when leaving tasks ===
  const viewEvents = [];
  ctx.kakera.bus.on("view:changed", (p) => viewEvents.push(p));
  assert.ok(findNode(detailMount, (n) => n.classList && n.classList.contains("detail-drawer")), "detail drawer must be open before navigate");

  ctx.kakera.navigate("tasks");
  assert.ok(findNode(detailMount, (n) => n.classList && n.classList.contains("detail-drawer")), "navigating to tasks must keep drawer open");

  ctx.kakera.navigate("settings");
  assert.equal(detailMount.children.length, 0, "navigating to settings must auto-close Detail Drawer");
  assert.deepEqual(Object.assign({}, viewEvents[viewEvents.length - 1]), { view: "settings", prev: "tasks" });

  ctx.kakera.navigate("tasks");
  ctx.kakera.bus.emit("detail:open", { id: "ffffffff00000001" });
  await new Promise((r) => setTimeout(r, 20));
  assert.ok(findNode(detailMount, (n) => n.classList && n.classList.contains("detail-drawer")));
  ctx.kakera.navigate("status");
  assert.equal(detailMount.children.length, 0, "navigating to status must auto-close Detail Drawer");
  assert.deepEqual(Object.assign({}, viewEvents[viewEvents.length - 1]), { view: "status", prev: "tasks" });

  // === Fix #7a: add.js stores error descriptors and re-translates on live locale change ===
  ctx.kakera.navigate("tasks");
  const addMount = domById.get("add-panel");
  domById.get("btn-add-open").dispatch("click");
  const addForm1 = findNode(addMount, (n) => n.tagName === "FORM");
  assert.ok(addForm1, "expected add form");
  await addForm1.dispatch("submit");
  const errEn = collectText(findNode(addMount, (n) => n.classList && n.classList.contains("alert")));
  assert.equal(errEn.trim(), "Please enter at least one download URI.");

  await ctx.kakeraI18n.setLocale("zh-CN");
  const errZh = collectText(findNode(addMount, (n) => n.classList && n.classList.contains("alert")));
  assert.equal(errZh.trim(), "请至少输入一个下载链接。", "add.js active error must re-translate on locale switch");

  // Also verify nested validator error descriptor re-translates both outer and inner messages.
  const uriArea = findNode(addMount, (n) => n.id === "add-uris");
  const proxyInp = findNode(addMount, (n) => n.id === "add-proxy-override");
  const addForm2 = findNode(addMount, (n) => n.tagName === "FORM");
  uriArea.value = "https://example.com/a.bin";
  uriArea.dispatch("input");
  proxyInp.value = "ftp://bad.proxy:21";
  proxyInp.dispatch("input");
  await addForm2.dispatch("submit");
  const optErrZh = collectText(findNode(addMount, (n) => n.classList && n.classList.contains("alert")));
  assert.ok(optErrZh.includes("选项 proxy_override 的值无效"), "expected zh-CN outer invalidOption error, got: " + optErrZh);
  assert.ok(optErrZh.includes("代理覆盖格式无效"), "expected zh-CN inner validator error, got: " + optErrZh);

  await ctx.kakeraI18n.setLocale("en");
  const optErrEn = collectText(findNode(addMount, (n) => n.classList && n.classList.contains("alert")));
  assert.ok(optErrEn.includes("Invalid value for proxy_override"), "expected en outer invalidOption error after locale switch, got: " + optErrEn);
  assert.ok(optErrEn.includes("Invalid proxy override"), "expected en inner validator error after locale switch, got: " + optErrEn);
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

const realI18nAndStoppedCountRegressionNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

function makeFakeNode(tag) {
  const attrs = new Map();
  const classSet = new Set();
  const upperTag = String(tag || "DIV").toUpperCase();
  const node = {
    tagName: upperTag,
    nodeType: 1,
    id: "",
    type: "",
    name: "",
    value: "",
    placeholder: "",
    title: "",
    selected: false,
    checked: false,
    disabled: false,
    hidden: false,
    open: false,
    textContent: "",
    style: (() => {
      const props = new Map();
      return {
        setProperty(k, v) { props.set(String(k), String(v)); },
        getPropertyValue(k) { return props.has(String(k)) ? props.get(String(k)) : ""; },
        removeProperty(k) { const prev = props.get(String(k)) || ""; props.delete(String(k)); return prev; },
      };
    })(),
    children: [],
    parentNode: null,
    listeners: {},
    get className() { return Array.from(classSet).join(" "); },
    set className(v) {
      classSet.clear();
      for (const tok of String(v || "").split(/\s+/)) if (tok) classSet.add(tok);
    },
    classList: {
      add(...xs) { for (const x of xs) if (x) classSet.add(x); },
      remove(...xs) { for (const x of xs) classSet.delete(x); },
      toggle(x, force) {
        if (force === undefined) { if (classSet.has(x)) classSet.delete(x); else classSet.add(x); return classSet.has(x); }
        if (force) classSet.add(x); else classSet.delete(x);
        return Boolean(force);
      },
      contains(x) { return classSet.has(x); },
    },
    setAttribute(k, v) {
      attrs.set(k, String(v));
      if (k === "id") node.id = String(v);
      if (k === "class") node.className = String(v);
      if (k === "placeholder") node.placeholder = String(v);
      if (k === "title") node.title = String(v);
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    appendChild(ch) {
      if (!ch) return ch;
      if (ch.nodeType === 11 && Array.isArray(ch.children)) {
        for (const sub of ch.children.slice()) node.appendChild(sub);
        return ch;
      }
      ch.parentNode = node;
      node.children.push(ch);
      return ch;
    },
    append(...items) { for (const it of items) node.appendChild(it); },
    replaceChildren(...items) {
      for (const old of node.children) old.parentNode = null;
      node.children = [];
      for (const it of items) node.appendChild(it);
    },
    removeChild(ch) {
      const i = node.children.indexOf(ch);
      if (i >= 0) {
        node.children.splice(i, 1);
        ch.parentNode = null;
      }
    },
    addEventListener(ev, fn) { if (!node.listeners[ev]) node.listeners[ev] = []; node.listeners[ev].push(fn); },
    dispatch(ev, evtObj) {
      const list = node.listeners[ev] || [];
      const event = evtObj || { preventDefault() {}, stopPropagation() {} };
      const results = [];
      for (const fn of list) results.push(fn(event));
      return Promise.all(results);
    },
    focus() {},
    querySelector(sel) { return findNode(node, (n) => matchesSelector(n, sel)); },
    querySelectorAll(sel) {
      const out = [];
      walkNodes(node, (n) => { if (matchesSelector(n, sel)) out.push(n); });
      return out;
    },
  };
  return node;
}

function walkNodes(root, fn) {
  if (!root) return;
  fn(root);
  for (const ch of root.children || []) walkNodes(ch, fn);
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

function matchesSelector(n, sel) {
  if (!n || !sel) return false;
  if (sel.startsWith("#")) return n.id === sel.slice(1);
  if (sel.startsWith(".")) return n.classList && n.classList.contains(sel.slice(1));
  if (sel.startsWith("[") && sel.endsWith("]")) {
    const attrName = sel.slice(1, -1);
    return n.getAttribute(attrName) !== null;
  }
  return n.tagName === sel.toUpperCase();
}

function collectText(root) {
  if (!root) return "";
  let s = root.textContent ? String(root.textContent) : "";
  for (const ch of root.children || []) s += " " + collectText(ch);
  return s;
}

async function main() {
  const domById = new Map();
  const rootTree = makeFakeNode("html");
  rootTree.setAttribute("lang", "en");
  rootTree.setAttribute("dir", "ltr");

  for (const id of [
    "view-tasks", "view-settings", "view-status", "nav-tasks", "nav-settings", "nav-status",
    "version-badge", "transport-pill", "api-secret", "btn-save-secret", "btn-add-open",
    "btn-refresh", "btn-poll", "btn-theme", "locale-select", "alert-banner",
    "stat-dl-speed", "stat-ul-speed", "stat-dl-limit", "stat-ul-limit",
    "stat-active", "stat-waiting", "stat-stopped", "stat-connections",
    "api-endpoint-label", "features-label", "last-updated",
    "confirm-dialog-mount", "auth-dialog-mount", "toast-container",
  ]) {
    const tag = id === "locale-select" ? "select" : "div";
    const el = makeFakeNode(tag);
    el.id = id;
    domById.set(id, el);
    rootTree.appendChild(el);
  }

  // Mirror static index.html fallback option inside #locale-select and a data-i18n label.
  const localeSelect = domById.get("locale-select");
  const initialOpt = makeFakeNode("option");
  initialOpt.value = "en";
  initialOpt.textContent = "English";
  localeSelect.appendChild(initialOpt);

  const addLabel = makeFakeNode("span");
  addLabel.setAttribute("data-i18n", "topbar.addDownload");
  addLabel.textContent = "+ Add Download";
  domById.get("btn-add-open").appendChild(addLabel);

  const sessionMap = new Map();
  const localMap = new Map();
  let sseOpts = null;
  let statsPayload = {
    download_speed: 0,
    upload_speed: 0,
    effective_download_limit: 0,
    effective_upload_limit: 0,
    active_connections: 0,
    num_active: 1,
    num_waiting: 2,
    num_stopped: 0,
    num_stopped_total: 4,
    counts: {},
  };

  function Node() {}
  function Element() {}
  Element.prototype = Object.create(Node.prototype);

  const ctx = {
    console, TextEncoder, TextDecoder, URL, URLSearchParams, AbortController, Intl, Node, Element,
    setTimeout, clearTimeout,
    setInterval() { return 1; },
    clearInterval() {},
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    navigator: { languages: ["en-US"], language: "en-US" },
    location: { protocol: "http:", hostname: "127.0.0.1", port: "6800", host: "127.0.0.1:6800", pathname: "/", search: "", hash: "" },
    history: { replaceState() {} },
    sessionStorage: {
      getItem: (k) => (sessionMap.has(k) ? sessionMap.get(k) : null),
      setItem: (k, v) => sessionMap.set(k, String(v)),
      removeItem: (k) => sessionMap.delete(k),
    },
    localStorage: {
      getItem: (k) => (localMap.has(k) ? localMap.get(k) : null),
      setItem: (k, v) => localMap.set(k, String(v)),
      removeItem: (k) => localMap.delete(k),
    },
    window: { addEventListener() {} },
    document: {
      readyState: "complete",
      hidden: false,
      documentElement: rootTree,
      createElement: makeFakeNode,
      createDocumentFragment() {
        return {
          nodeType: 11,
          children: [],
          appendChild(c) { if (c) this.children.push(c); return c; },
          append(...items) { for (const it of items) this.appendChild(it); },
        };
      },
      getElementById(id) {
        if (domById.has(id)) return domById.get(id);
        return findNode(rootTree, (n) => n.id === id);
      },
      querySelectorAll(sel) {
        const out = [];
        walkNodes(rootTree, (n) => { if (matchesSelector(n, sel)) out.push(n); });
        return out;
      },
      addEventListener() {},
    },
    fetch: async (url) => {
      if (typeof url === "string" && url.startsWith("/locales/") && url.endsWith(".json")) {
        const diskPath = path.join(assetsDir, url.replace(/^\/+/, ""));
        const raw = fs.readFileSync(diskPath, "utf8");
        return { status: 200, ok: true, json: async () => JSON.parse(raw), text: async () => raw };
      }
      if (url === "/kakera/api/v1/health" || url === "/healthz") {
        return {
          status: 200,
          ok: true,
          headers: { get: (k) => (String(k).toLowerCase() === "content-type" ? "application/json" : "") },
          json: async () => ({ status: "ok" }),
          text: async () => JSON.stringify({ status: "ok" }),
        };
      }
      if (url === "/kakera/api/v1/version") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ version: "v0.1.0", protocols: ["http", "bt"], features: ["sse"] }) };
      }
      if (url === "/kakera/api/v1/stats") {
        return { status: 200, ok: true, text: async () => JSON.stringify(statsPayload) };
      }
      if (typeof url === "string" && url.startsWith("/kakera/api/v1/tasks")) {
        return { status: 200, ok: true, text: async () => JSON.stringify({ total: 0, items: [] }) };
      }
      return { status: 404, ok: false, text: async () => JSON.stringify({ code: "not_found", message: "not found" }) };
    },
  };
  ctx.globalThis = ctx;
  ctx.kakeraSseClient = {
    create(opts) {
      sseOpts = opts;
      return {
        connect() { if (opts.onStateChange) opts.onStateChange("connected", { reconnects: 0, droppedTotal: 0 }); },
        reconnectNow() { if (opts.onStateChange) opts.onStateChange("connected", { reconnects: 0, droppedTotal: 0 }); },
        disconnect() { if (opts.onStateChange) opts.onStateChange("idle", { reconnects: 0, droppedTotal: 0 }); },
        getStats() { return { reconnects: 0, droppedTotal: 0, lastEventAt: null, lastEventType: "" }; },
      };
    },
  };

  // Load REAL i18n.js + app.js + status.js (NO mocked getLocales or mocked onChange!).
  for (const rel of [
    "i18n.js",
    "js/config-validators.js",
    "js/api-client.js",
    "app.js",
    "js/status.js",
  ]) {
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
  }

  // Wait for real i18n.init() + app.js boot() to settle.
  await new Promise((r) => setTimeout(r, 60));

  // Verify real i18n.js API shape (getAvailableLocales, NOT getLocales).
  assert.equal(typeof ctx.kakeraI18n.getAvailableLocales, "function", "real i18n.js must export getAvailableLocales()");
  assert.equal(ctx.kakeraI18n.getLocales, undefined, "test must use real i18n.js without mocked getLocales()");

  // === Regression #1: #locale-select populated with all 4 real locales ===
  assert.deepEqual(
    localeSelect.children.map((o) => o.value),
    ["en", "zh-CN", "zh-TW", "ja"],
    "#locale-select must populate all 4 locales from real i18n.getAvailableLocales()"
  );
  assert.deepEqual(
    localeSelect.children.map((o) => o.textContent),
    ["English", "简体中文", "繁體中文", "日本語"]
  );
  assert.equal(localeSelect.value, "en");
  assert.equal(typeof ctx.kakera.state.locale, "string");
  assert.equal(ctx.kakera.state.locale, "en");

  // === Regression #2: real i18n.onChange(LocaleInfo) sets string kakera.state.locale & syncs #locale-select ===
  const seenModuleLocales = [];
  ctx.kakera.register("localeSpy", {
    onLocaleChange(loc) {
      seenModuleLocales.push(loc);
    },
  });

  localeSelect.value = "zh-CN";
  await localeSelect.dispatch("change");
  await new Promise((r) => setTimeout(r, 40));

  assert.equal(typeof ctx.kakera.state.locale, "string", "kakera.state.locale must be a string, not LocaleInfo object");
  assert.equal(ctx.kakera.state.locale, "zh-CN", "kakera.state.locale must be 'zh-CN', not [object Object]");
  assert.notEqual(String(ctx.kakera.state.locale), "[object Object]");
  assert.equal(localeSelect.value, "zh-CN", "#locale-select.value must remain synced to 'zh-CN'");
  assert.equal(localeSelect.children.find((o) => o.value === "zh-CN").selected, true);
  assert.equal(rootTree.getAttribute("lang"), "zh-CN");
  assert.equal(addLabel.textContent, "+ 添加下载");
  assert.equal(seenModuleLocales[seenModuleLocales.length - 1], "zh-CN");
  assert.equal(localMap.get("kakera_locale"), "zh-CN");
  const formattedTime = ctx.kakera.formatTimeOnly(Date.now());
  assert.ok(formattedTime && !formattedTime.endsWith("Z"), "formatTimeOnly must format with valid string locale, got: " + formattedTime);

  // Programmatic i18n.setLocale() must also update kakera.state.locale and sync #locale-select.value.
  assert.equal(await ctx.kakeraI18n.setLocale("ja"), true);
  assert.equal(ctx.kakera.state.locale, "ja");
  assert.equal(localeSelect.value, "ja");
  assert.equal(localeSelect.children.find((o) => o.value === "ja").selected, true);
  assert.equal(rootTree.getAttribute("lang"), "ja");

  assert.equal(await ctx.kakeraI18n.setLocale("zh-TW"), true);
  assert.equal(ctx.kakera.state.locale, "zh-TW");
  assert.equal(localeSelect.value, "zh-TW");
  assert.equal(await ctx.kakeraI18n.setLocale("en"), true);

  // === Regression #3a: app.js #stat-stopped reflects current num_stopped (0), not monotonic num_stopped_total (4) ===
  assert.equal(domById.get("stat-active").textContent, "1");
  assert.equal(domById.get("stat-waiting").textContent, "2");
  assert.equal(domById.get("stat-stopped").textContent, "0", "#stat-stopped must display current num_stopped (0), not num_stopped_total (4)");

  // Verify non-zero current num_stopped < num_stopped_total also renders num_stopped.
  statsPayload = Object.assign({}, statsPayload, { num_stopped: 2, num_stopped_total: 7 });
  await ctx.kakera.refreshAll(true);
  assert.equal(domById.get("stat-stopped").textContent, "2");

  // Verify SSE global_stat_updated after purge drops #stat-stopped back to 0 even with num_stopped_total = 7.
  assert.ok(sseOpts && typeof sseOpts.onEvent === "function");
  sseOpts.onEvent("global_stat_updated", {
    stat: {
      download_speed: 0,
      upload_speed: 0,
      effective_download_limit: 0,
      effective_upload_limit: 0,
      num_active: 1,
      num_waiting: 2,
      num_stopped: 0,
      num_stopped_total: 7,
    },
  });
  assert.equal(domById.get("stat-stopped").textContent, "0", "SSE global_stat_updated must set #stat-stopped to current num_stopped (0)");

  // === Regression #3b: status.js 10-state fallback breakdown reflects num_stopped (0), not num_stopped_total (4) ===
  statsPayload = Object.assign({}, statsPayload, { num_active: 1, num_waiting: 2, num_stopped: 0, num_stopped_total: 4, counts: {} });
  await ctx.kakera.refreshAll(true);
  ctx.kakera.navigate("status");
  await new Promise((r) => setTimeout(r, 30));

  const statusRoot = domById.get("view-status");
  function getStatusStoppedText() {
    const items = statusRoot.querySelectorAll(".state-bar-item");
    for (const item of items) {
      if (findNode(item, (n) => n.classList && n.classList.contains("state-bar-dot--stopped"))) {
        const countEl = findNode(item, (n) => n.classList && n.classList.contains("state-bar-count"));
        return countEl ? countEl.textContent.trim() : "";
      }
    }
    return "";
  }
  function getStatusTotalTasksText() {
    const cards = statusRoot.querySelectorAll(".metric-card");
    for (const card of cards) {
      if (collectText(card).includes("Total Tasks")) {
        const val = findNode(card, (n) => n.classList && n.classList.contains("metric-value"));
        return val ? val.textContent.trim() : "";
      }
    }
    return "";
  }

  assert.equal(getStatusStoppedText(), "0 (0%)", "status.js stopped bucket must reflect num_stopped: 0, not num_stopped_total: 4");
  assert.equal(getStatusTotalTasksText(), "3", "status.js total tasks must be 1 + 2 + 0 = 3, not 7");

  // Also verify status.js displays num_stopped = 2 when num_stopped_total = 9.
  statsPayload = Object.assign({}, statsPayload, { num_active: 1, num_waiting: 2, num_stopped: 2, num_stopped_total: 9, counts: {} });
  await ctx.kakera.refreshAll(true);
  assert.equal(getStatusStoppedText(), "2 (40%)", "status.js stopped bucket must reflect num_stopped: 2 (40% of 5)");
  assert.equal(getStatusTotalTasksText(), "5", "status.js total tasks must be 1 + 2 + 2 = 5");

  // And verify fallback to num_stopped_total only when num_stopped is undefined.
  ctx.kakera.state.globalStat = { num_active: 0, num_waiting: 0, num_stopped_total: 4, counts: {} };
  ctx.kakera.navigate("status");
  assert.equal(getStatusStoppedText(), "4 (100%)", "status.js must fall back to num_stopped_total when num_stopped is undefined");
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

const compatPrefixPartialSyntaxAndCollisionNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];
const baseSnapshotJSON = fs.readFileSync(process.argv[3], "utf8");

function matchesSelector(el, sel) {
  if (!el || el.nodeType !== 1) return false;
  sel = sel.trim();
  const attrMatch = /^\[([a-zA-Z0-9_-]+)(?:="([^"]*)")?\]$/.exec(sel);
  if (attrMatch) {
    const val = el.getAttribute(attrMatch[1]);
    if (val === null) return false;
    return attrMatch[2] === undefined ? true : val === attrMatch[2];
  }
  if (sel.startsWith(".")) return el.classList.contains(sel.slice(1));
  if (sel.startsWith("#")) return el.id === sel.slice(1);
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
    this.value = "";
    this.checked = false;
    this.disabled = false;
    this.type = "";
    this.placeholder = "";
    this.id = "";
    this.title = "";
    this.validity = { badInput: false };
    this.selectionStart = 0;
    this.selectionEnd = 0;
  }
  get textContent() {
    if (this.children.length === 0) return this._text;
    return this.children.map((c) => c.textContent).join("");
  }
  set textContent(v) {
    this._text = String(v ?? "");
    this.children = [];
  }
  setAttribute(k, v) {
    const sv = String(v);
    this._attrs.set(k, sv);
    if (k === "id") this.id = sv;
    if (k === "class") this.className = sv;
  }
  getAttribute(k) {
    if (k === "id" && this.id) return this.id;
    if (k === "class" && this.className) return this.className;
    return this._attrs.has(k) ? this._attrs.get(k) : null;
  }
  removeAttribute(k) {
    this._attrs.delete(k);
    if (k === "id") this.id = "";
  }
  appendChild(child) {
    if (!child) return child;
    if (child.tagName === "FRAGMENT") {
      for (const c of child.children.slice()) this.appendChild(c);
      child.children = [];
      return child;
    }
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
  removeChild(child) {
    const idx = this.children.indexOf(child);
    if (idx !== -1) {
      this.children.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  replaceChildren(...nodes) {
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
    this.dispatchEvent({ type: "click", defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } });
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
}

const doc = {
  activeElement: null,
  createElement: (tag) => new FakeElement(tag),
  createTextNode: (t) => ({ nodeType: 3, textContent: String(t), parentNode: null }),
  createDocumentFragment: () => new FakeElement("fragment"),
  getElementById: () => null,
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

const WANT_SYNTAX_ERR = formatT("cfg.err.invalidPathPrefix");
const WANT_CTRL_ERR = formatT("cfg.err.controlChars");
const WANT_COLLISION_ERR = formatT("cfg.err.compatPrefixCollision");
assert.ok(WANT_SYNTAX_ERR && WANT_CTRL_ERR && WANT_COLLISION_ERR && WANT_SYNTAX_ERR !== WANT_COLLISION_ERR);

async function flush() {
  for (let i = 0; i < 4; i++) await new Promise((r) => setTimeout(r, 0));
}

async function mountPanel(initialPrefixes) {
  const patchCalls = [];
  const makeSnap = () => {
    const snap = JSON.parse(baseSnapshotJSON);
    snap.values.compat.aria2.path_prefix = initialPrefixes.aria2;
    snap.values.compat.qbittorrent.path_prefix = initialPrefixes.qbittorrent;
    snap.values.compat.transmission.path_prefix = initialPrefixes.transmission;
    return snap;
  };
  let curSnap = makeSnap();

  const sandbox = {
    console, Date, Math, URL, TextEncoder, Intl, setTimeout, clearTimeout,
    Element: FakeElement,
    document: doc,
    window: null,
    location: { hash: "" },
    kakera: {
      bus: { on() {}, emit() {} },
      state: { capabilities: { apiV1: true, hasRuntimeConfig: true, hasConfigReload: true } },
      t: formatT,
      showToast() {},
      showError() {},
      formatBytes: (n) => String(n) + " B",
      formatErrorDetail: (err) => String(err && err.message ? err.message : ""),
      confirm: async () => true,
      refreshCapabilities() {},
      register() {},
      apiFetch: async (url, init) => {
        if (init.method === "GET") return curSnap;
        if (init.method === "PATCH") {
          patchCalls.push(init.body.patch);
          const next = JSON.parse(JSON.stringify(curSnap));
          for (const [k, v] of Object.entries(init.body.patch || {})) {
            if (k === "compat.aria2.path_prefix") next.values.compat.aria2.path_prefix = v;
            if (k === "compat.qbittorrent.path_prefix") next.values.compat.qbittorrent.path_prefix = v;
            if (k === "compat.transmission.path_prefix") next.values.compat.transmission.path_prefix = v;
          }
          curSnap = next;
          return { result: { applied: Object.keys(init.body.patch || {}) }, snapshot: curSnap };
        }
        return {};
      },
    },
  };
  sandbox.globalThis = sandbox;
  sandbox.window = sandbox;

  const ctx = vm.createContext(sandbox);
  for (const rel of ["config-validators.js", "task-options.js", "config-widgets.js", "config-panel.js"]) {
    vm.runInContext(fs.readFileSync(path.join(assetsDir, "js", rel), "utf8"), ctx, { filename: rel });
  }

  let rendered = null;
  const saveBar = doc.createElement("div");
  const cfgMod = sandbox.kakeraConfigPanel.create({
    kakera: sandbox.kakera,
    isActive: () => true,
    getActiveSection: () => "cfg-compat",
    requestRender: () => {
      rendered = cfgMod.renderSection("cfg-compat");
      cfgMod.renderSaveBar(saveBar);
    },
    requestChromeRender: () => { cfgMod.renderSaveBar(saveBar); },
    navigateSection: () => {},
    refreshBTBans: () => {},
    suppressRemoteChange: () => {},
  });

  await cfgMod.ensureLoaded(true);
  await flush();
  rendered = cfgMod.renderSection("cfg-compat");
  cfgMod.renderSaveBar(saveBar);

  const setInput = (key, val) => {
    const inp = rendered.querySelector('[data-cfg-input="' + key + '"]');
    assert.ok(inp, "missing input for " + key);
    inp.value = val;
    inp.dispatchEvent({ type: "input" });
  };
  const getFieldState = (key) => {
    const card = rendered.querySelector('[data-cfg-key="' + key + '"]');
    assert.ok(card, "missing card for " + key);
    const inp = card.querySelector('[data-cfg-input="' + key + '"]');
    assert.ok(inp, "missing input for " + key);
    const errEl = card.querySelector(".opt-error");
    const errText = errEl && !errEl.classList.contains("hidden") ? errEl.textContent : "";
    assert.equal(card.classList.contains("is-invalid"), Boolean(errText), "card is-invalid mismatch for " + key);
    assert.equal(inp.getAttribute("aria-invalid"), errText ? "true" : "false", "aria-invalid mismatch for " + key);
    return errText;
  };
  const clickSave = async () => {
    const btn = saveBar.querySelector('[data-cfg-action="save"]');
    assert.ok(btn, "expected save button visible in save bar");
    btn.click();
    await flush();
  };

  return { setInput, getError: getFieldState, clickSave, patchCalls };
}

const ARIA2_KEY = "compat.aria2.path_prefix";
const QB_KEY = "compat.qbittorrent.path_prefix";
const TR_KEY = "compat.transmission.path_prefix";

async function main() {
  // 1. Default empty prefixes: aria2="bad", qbittorrent="" (untouched default -> /api/v2), transmission="/api/v2".
  // aria2 must keep its syntax error AND qbittorrent + transmission must BOTH report the collision.
  {
    const p = await mountPanel({ aria2: "", qbittorrent: "", transmission: "" });
    p.setInput(ARIA2_KEY, "bad");
    p.setInput(TR_KEY, "/api/v2");
    assert.equal(p.getError(ARIA2_KEY), WANT_SYNTAX_ERR, "aria2 must keep syntax error");
    assert.equal(p.getError(QB_KEY), WANT_COLLISION_ERR, "qbittorrent (intrinsic /api/v2) must show collision error");
    assert.equal(p.getError(TR_KEY), WANT_COLLISION_ERR, "transmission (/api/v2) must show collision error");
    await p.clickSave();
    assert.equal(p.patchCalls.length, 0, "save must stay blocked while syntax + collision errors exist");

    // Fixing transmission clears the collision on BOTH qbittorrent and transmission, while aria2 keeps syntax error.
    p.setInput(TR_KEY, "/tr");
    assert.equal(p.getError(ARIA2_KEY), WANT_SYNTAX_ERR, "aria2 must still show syntax error");
    assert.equal(p.getError(QB_KEY), "", "qbittorrent collision must clear once resolved");
    assert.equal(p.getError(TR_KEY), "", "transmission collision must clear once resolved");
    await p.clickSave();
    assert.equal(p.patchCalls.length, 0, "save must remain blocked while aria2 syntax error persists");

    // Fixing aria2 allows saving cleanly without including untouched qbittorrent in the PATCH.
    p.setInput(ARIA2_KEY, "/a2");
    assert.equal(p.getError(ARIA2_KEY), "");
    assert.equal(p.getError(QB_KEY), "");
    assert.equal(p.getError(TR_KEY), "");
    await p.clickSave();
    assert.equal(p.patchCalls.length, 1, "save should succeed once all errors are fixed");
    assert.deepEqual(Object.assign({}, p.patchCalls[0]), {
      [ARIA2_KEY]: "/a2",
      [TR_KEY]: "/tr",
    });
  }

  // 2. All 3 drafted from custom prefixes: aria2="bad", qbittorrent="" (drafted -> /api/v2), transmission="/api/v2".
  {
    const p = await mountPanel({ aria2: "/a2", qbittorrent: "/qb", transmission: "/tr" });
    p.setInput(ARIA2_KEY, "bad");
    p.setInput(QB_KEY, "");
    p.setInput(TR_KEY, "/api/v2");
    assert.equal(p.getError(ARIA2_KEY), WANT_SYNTAX_ERR);
    assert.equal(p.getError(QB_KEY), WANT_COLLISION_ERR);
    assert.equal(p.getError(TR_KEY), WANT_COLLISION_ERR);
    await p.clickSave();
    assert.equal(p.patchCalls.length, 0);
  }

  // 3. Explicit duplicate among the remaining 2 valid fields: aria2="bad\nctrl", qbittorrent="/dup", transmission="/dup".
  {
    const p = await mountPanel({ aria2: "", qbittorrent: "", transmission: "" });
    p.setInput(ARIA2_KEY, "bad\nctrl");
    p.setInput(QB_KEY, "/dup");
    p.setInput(TR_KEY, "/dup");
    assert.equal(p.getError(ARIA2_KEY), WANT_CTRL_ERR, "invalid field must preserve its exact error (controlChars)");
    assert.equal(p.getError(QB_KEY), WANT_COLLISION_ERR);
    assert.equal(p.getError(TR_KEY), WANT_COLLISION_ERR);
    await p.clickSave();
    assert.equal(p.patchCalls.length, 0);
  }

  // 4. Reserved prefix syntax error (canonical slash shape) on qbittorrent must NOT be overwritten,
  // while case-insensitive child-subpath collision between aria2 ("") and transmission ("/JSONRPC/sub") IS reported.
  {
    const p = await mountPanel({ aria2: "", qbittorrent: "", transmission: "" });
    p.setInput(QB_KEY, "/kakera");
    p.setInput(TR_KEY, "/JSONRPC/sub");
    assert.equal(p.getError(QB_KEY), WANT_SYNTAX_ERR, "reserved /kakera must keep syntax error");
    assert.equal(p.getError(ARIA2_KEY), WANT_COLLISION_ERR, "aria2 (intrinsic /jsonrpc) must show collision");
    assert.equal(p.getError(TR_KEY), WANT_COLLISION_ERR, "transmission (/JSONRPC/sub) must show collision");
    await p.clickSave();
    assert.equal(p.patchCalls.length, 0);
  }

  // 5. Syntax error on transmission while aria2 and qbittorrent collide explicitly.
  {
    const p = await mountPanel({ aria2: "", qbittorrent: "", transmission: "" });
    p.setInput(ARIA2_KEY, "/dup");
    p.setInput(QB_KEY, "/dup");
    p.setInput(TR_KEY, "bad");
    assert.equal(p.getError(ARIA2_KEY), WANT_COLLISION_ERR);
    assert.equal(p.getError(QB_KEY), WANT_COLLISION_ERR);
    assert.equal(p.getError(TR_KEY), WANT_SYNTAX_ERR);
    await p.clickSave();
    assert.equal(p.patchCalls.length, 0);
  }

  // 6. Valid non-colliding fields stay clean when 1 field has a syntax error, and 2 syntax errors leave the 3rd valid field clean.
  {
    const p = await mountPanel({ aria2: "", qbittorrent: "", transmission: "" });
    p.setInput(ARIA2_KEY, "bad");
    p.setInput(QB_KEY, "/qb");
    p.setInput(TR_KEY, "/tr");
    assert.equal(p.getError(ARIA2_KEY), WANT_SYNTAX_ERR);
    assert.equal(p.getError(QB_KEY), "", "valid non-colliding qbittorrent must have no error");
    assert.equal(p.getError(TR_KEY), "", "valid non-colliding transmission must have no error");

    p.setInput(QB_KEY, "/kakera/sub");
    assert.equal(p.getError(ARIA2_KEY), WANT_SYNTAX_ERR);
    assert.equal(p.getError(QB_KEY), WANT_SYNTAX_ERR);
    assert.equal(p.getError(TR_KEY), "", "single remaining valid field must have no collision error");
    await p.clickSave();
    assert.equal(p.patchCalls.length, 0);
  }
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

const locationAndPiecesRuntimeNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

function matchesSimpleSelector(el, sel) {
  const s = String(sel || "").trim();
  if (!s) return false;
  const attrMatch = s.match(/^\[([^=\]]+)="([^"]*)"\]$/);
  if (attrMatch) return el.getAttribute(attrMatch[1]) === attrMatch[2];
  if (s.startsWith("#")) return el.id === s.slice(1);
  if (s.startsWith(".")) return el.classList.contains(s.slice(1));
  return el.tagName === s.toUpperCase();
}

function makeFakeNode(tag) {
  const attrs = new Map();
  const classSet = new Set();
  const node = {
    tagName: String(tag || "DIV").toUpperCase(),
    nodeType: 1,
    _connectedRoot: false,
    id: "",
    type: "",
    name: "",
    value: "",
    checked: false,
    disabled: false,
    hidden: false,
    textContent: "",
    style: (() => {
      const props = new Map();
      return {
        setProperty(k, v) { props.set(String(k), String(v)); },
        getPropertyValue(k) { return props.has(String(k)) ? props.get(String(k)) : ""; },
        removeProperty(k) { const prev = props.get(String(k)) || ""; props.delete(String(k)); return prev; },
      };
    })(),
    children: [],
    parentNode: null,
    listeners: {},
    get isConnected() {
      let cur = node;
      while (cur) {
        if (cur._connectedRoot) return true;
        cur = cur.parentNode || null;
      }
      return false;
    },
    closest(selector) {
      const parts = String(selector || "").split(",").map((p) => p.trim()).filter(Boolean);
      let cur = node;
      while (cur) {
        for (const p of parts) {
          if (matchesSimpleSelector(cur, p)) return cur;
        }
        cur = cur.parentNode || null;
      }
      return null;
    },
    get innerHTML() { throw new Error("unexpected innerHTML read"); },
    set innerHTML(_v) { throw new Error("forbidden innerHTML write"); },
    get className() { return Array.from(classSet).join(" "); },
    set className(v) {
      classSet.clear();
      for (const tok of String(v || "").split(/\s+/)) if (tok) classSet.add(tok);
    },
    classList: {
      add(...xs) { for (const x of xs) if (x) classSet.add(x); },
      remove(...xs) { for (const x of xs) classSet.delete(x); },
      contains(x) { return classSet.has(x); },
    },
    setAttribute(k, v) {
      attrs.set(k, String(v));
      if (k === "id") node.id = String(v);
      if (k === "class") node.className = String(v);
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    appendChild(ch) {
      if (!ch) return ch;
      if (ch.nodeType === 11 && Array.isArray(ch.children)) {
        for (const sub of ch.children.slice()) node.appendChild(sub);
        return ch;
      }
      ch.parentNode = node;
      node.children.push(ch);
      return ch;
    },
    append(...items) { for (const it of items) node.appendChild(it); },
    removeChild(ch) {
      const idx = node.children.indexOf(ch);
      if (idx >= 0) {
        node.children.splice(idx, 1);
        ch.parentNode = null;
      }
      return ch;
    },
    replaceChildren(...items) {
      for (const ch of node.children) ch.parentNode = null;
      node.children = [];
      for (const it of items) node.appendChild(it);
    },
    addEventListener(ev, fn) {
      if (!node.listeners[ev]) node.listeners[ev] = [];
      node.listeners[ev].push(fn);
    },
    dispatch(ev, evtObj) {
      const list = (node.listeners[ev] || []).slice();
      const event = evtObj || { preventDefault() {}, stopPropagation() {}, target: node };
      const results = [];
      for (const fn of list) results.push(fn(event));
      return Promise.all(results);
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

function findAllNodes(root, pred, out = []) {
  if (!root) return out;
  if (pred(root)) out.push(root);
  for (const ch of root.children || []) findAllNodes(ch, pred, out);
  return out;
}

function collectText(root) {
  if (!root) return "";
  let s = root.textContent ? String(root.textContent) : "";
  for (const ch of root.children || []) s += " " + collectText(ch);
  return s;
}

function formatTemplate(tpl, params) {
  let out = String(tpl || "");
  if (params && typeof params === "object") {
    for (const [k, v] of Object.entries(params)) {
      out = out.replaceAll("{" + k + "}", String(v));
    }
  }
  return out;
}

async function flushMicrotasks() {
  for (let i = 0; i < 6; i++) await Promise.resolve();
  await new Promise((r) => setTimeout(r, 15));
}

async function main() {
  const detailMount = makeFakeNode("div");
  detailMount.id = "detail-drawer-mount";
  detailMount._connectedRoot = true;
  let activeElement = null;
  const intervals = new Map();
  let nextIntervalId = 1;
  const registered = new Map();
  const toasts = [];
  let refreshAllCount = 0;

  const tasksById = new Map();
  const peersById = new Map();
  const locationCalls = [];
  let locationHandler = null;
  let taskGetCount = 0;

  const t = (key, params, fallback) => formatTemplate(fallback !== undefined ? fallback : key, params);

  const ctx = {
    console,
    TextEncoder,
    TextDecoder,
    URL,
    URLSearchParams,
    encodeURIComponent,
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    setTimeout,
    clearTimeout,
    setInterval(fn) {
      const id = nextIntervalId++;
      intervals.set(id, fn);
      return id;
    },
    clearInterval(id) {
      intervals.delete(id);
    },
    document: {
      hidden: false,
      get activeElement() { return activeElement; },
      createElement: makeFakeNode,
      createDocumentFragment() {
        return {
          nodeType: 11,
          children: [],
          appendChild(c) { if (c) this.children.push(c); return c; },
          append(...items) { for (const it of items) this.appendChild(it); },
        };
      },
      getElementById(id) { return id === "detail-drawer-mount" ? detailMount : null; },
      addEventListener() {},
    },
  };
  ctx.globalThis = ctx;
  ctx.kakera = {
    t,
    i18nKey: (k) => k,
    renderMessage(desc) {
      if (!desc) return "";
      if (typeof desc === "string") return desc;
      return t(desc.key || "", desc.params || null, desc.fallback !== undefined ? desc.fallback : desc.key);
    },
    formatBytes: (n) => String(n) + " B",
    formatSpeed: (n) => String(n) + " B/s",
    formatETA: () => "--",
    formatTimestamp: (v) => String(v || "--"),
    formatProtocol: (p) => String(p || "bt"),
    normalizeProtocol: (p) => String(p || "bt"),
    formatState: (s) => String(s || "unknown"),
    formatErrorKind: (k) => String(k || ""),
    formatErrorDetail: (e) => String(e && e.message ? e.message : e || ""),
    deriveTaskName: (tk) => tk.name || tk.id,
    showToast(key, params, kind, fallback) {
      toasts.push({ key, kind, msg: t(key, params, fallback) });
    },
    showError(key, params, err, fallback) {
      const merged = Object.assign({ message: String(err && err.message ? err.message : err || "") }, params || {});
      toasts.push({ key, kind: "err", msg: t(key, merged, fallback) });
    },
    refreshAll() {
      refreshAllCount++;
      return Promise.resolve(true);
    },
    register(name, mod) { registered.set(name, mod); },
    state: {
      tasksById,
      capabilities: { apiV1: true, hasBT: true, hasTrackers: true },
    },
    bus: { on() { return () => {}; } },
    apiFetch: async (url, init) => {
      const method = (init && init.method) || "GET";
      if (method === "POST" && url.endsWith("/location")) {
        const call = { url, method, body: init && init.body ? Object.assign({}, init.body) : null };
        locationCalls.push(call);
        if (locationHandler) return locationHandler(call);
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/location".length));
        const cur = tasksById.get(id);
        // Mirror backend admitMoveLocation HTTP 409 check on active/resolving/seeding without auto_resume.
        if (
          cur &&
          (cur.state === "active" || cur.state === "resolving" || cur.state === "seeding") &&
          call.body &&
          call.body.dir !== cur.dir &&
          !call.body.auto_resume
        ) {
          throw Object.assign(
            new Error("illegal_state: cannot move active task " + id + " without auto-resume"),
            { status: 409, code: "illegal_state" }
          );
        }
        const shouldResume =
          (cur && (cur.state === "active" || cur.state === "resolving" || cur.state === "seeding") && Boolean(call.body.auto_resume)) ||
          (cur && (cur.state === "paused" || cur.state === "error") && Boolean(call.body.resume));
        const next = Object.assign({}, cur, { dir: call.body.dir, state: shouldResume ? "pending" : cur.state });
        tasksById.set(id, next);
        return next;
      }
      if (url.endsWith("/options")) return { effective: {}, overrides: {} };
      if (url.endsWith("/peers")) {
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/peers".length));
        return { task_id: id, peers: peersById.get(id) || [] };
      }
      if (url.startsWith("/kakera/api/v1/tasks/")) {
        taskGetCount++;
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length));
        const tk = tasksById.get(id);
        if (!tk) throw Object.assign(new Error("not found"), { status: 404 });
        return tk;
      }
      return {};
    },
  };

  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "detail.js"), "utf8"), ctx, { filename: "js/detail.js" });
  const detailMod = registered.get("detail");
  assert.ok(detailMod, "detail module must register");
  detailMod.mount();

  function mkTask(id, overrides) {
    return Object.assign({
      id,
      name: "task-" + id,
      protocol: "bt",
      state: "seeding",
      dir: "/downloads/seed",
      files: [],
      progress: { total_length: 10000, completed_length: 9990, uploaded_length: 0, num_pieces: 1000, piece_length: 10, bitfield: "ff".repeat(124) + "fe" },
      metrics: { download_speed: 0, upload_speed: 0, connections: 1, num_seeders: 1 },
    }, overrides || {});
  }

  // 1) Pieces percentage rounding (never rounds <100% up to 100%; exact 0% and 100%; trims padding bits).
  const piecesCases = [
    { id: "00000000000000a1", numPieces: 1000, bitfield: "ff".repeat(124) + "fe", want: "Pieces: 999 / 1000 (99.9%)" },
    { id: "00000000000000a2", numPieces: 1000, bitfield: "ff".repeat(125), want: "Pieces: 1000 / 1000 (100%)" },
    { id: "00000000000000a3", numPieces: 1000, bitfield: "00".repeat(125), want: "Pieces: 0 / 1000 (0%)" },
    { id: "00000000000000a4", numPieces: 5, bitfield: "f8", want: "Pieces: 5 / 5 (100%)" },
    { id: "00000000000000a5", numPieces: 5, bitfield: "f0", want: "Pieces: 4 / 5 (80.0%)" },
    { id: "00000000000000a6", numPieces: 10000, bitfield: "80" + "00".repeat(1249), want: "Pieces: 1 / 10000 (0.0%)" },
  ];
  for (const tc of piecesCases) {
    tasksById.set(tc.id, mkTask(tc.id, {
      progress: { total_length: tc.numPieces * 16, completed_length: tc.numPieces * 16, num_pieces: tc.numPieces, piece_length: 16, bitfield: tc.bitfield },
    }));
    detailMod.open(tc.id);
    await flushMicrotasks();
    const piecesTab = findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "pieces");
    assert.ok(piecesTab, "expected Pieces tab for " + tc.id);
    piecesTab.dispatch("click");
    await flushMicrotasks();
    const head = findNode(detailMount, (n) => n.classList.contains("detail-pieces-head"));
    assert.ok(head, "expected detail-pieces-head for " + tc.id);
    assert.ok(collectText(head).includes(tc.want), "Pieces head mismatch for " + tc.id + ": got " + JSON.stringify(collectText(head)) + ", want substring " + JSON.stringify(tc.want));
  }

  // 2) Peers tab bitfieldProgressPct trims trailing padding bits using num_pieces and never rounds <100% up to 100%.
  tasksById.set("00000000000000b1", mkTask("00000000000000b1", {
    state: "active",
    progress: { total_length: 80, completed_length: 64, num_pieces: 5, piece_length: 16, bitfield: "f0" },
  }));
  peersById.set("00000000000000b1", [
    { ip: "198.51.100.1", port: 6881, peer_id: "seeder-pad", bitfield: "f8", seeder: true },
    { ip: "198.51.100.2", port: 6882, peer_id: "spare-bits", bitfield: "ff", seeder: true },
    { ip: "198.51.100.3", port: 6883, peer_id: "four-of-five", bitfield: "f0", seeder: false },
    { ip: "198.51.100.4", port: 6884, peer_id: "truncated", bitfield: "80", seeder: false },
    { ip: "198.51.100.5", port: 6885, peer_id: "empty-bf", bitfield: "", seeder: false },
  ]);
  detailMod.open("00000000000000b1");
  await flushMicrotasks();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "peers").dispatch("click");
  await flushMicrotasks();
  const peerRows5 = findAllNodes(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "TR");
  assert.deepEqual(
    peerRows5.map((tr) => tr.children[2].textContent),
    ["100%", "100%", "80.0%", "20.0%", "--"],
    "5-piece peer bitfield percentages must trim padding bits and honor num_pieces"
  );

  tasksById.set("00000000000000b2", mkTask("00000000000000b2", {
    state: "active",
    progress: { total_length: 16000, completed_length: 15984, num_pieces: 1000, piece_length: 16, bitfield: "ff".repeat(124) + "fe" },
  }));
  peersById.set("00000000000000b2", [
    {
      ip: "198.51.100.9",
      port: 6889,
      peer_id: "almost-done",
      bitfield: "ff".repeat(124) + "fe",
      seeder: false,
      download_speed: 204800,
      upload_speed: 4096,
    },
  ]);
  detailMod.open("00000000000000b2");
  await flushMicrotasks();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "peers").dispatch("click");
  await flushMicrotasks();
  const peerRow1000 = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "TR");
  assert.equal(peerRow1000.children[2].textContent, "99.9%", "999/1000 peer bitfield must render 99.9%, never 100%");
  assert.equal(peerRow1000.children[5].textContent, "4096 B/s", "Peers DL Speed column must render peer's download (API upload_speed)");
  assert.equal(peerRow1000.children[6].textContent, "204800 B/s", "Peers UL Speed column must render peer's upload (API download_speed)");

  // 3) Relocate card: active/resolving/seeding lock auto-resume checked+disabled and send auto_resume: true, resume: true.
  for (const reqState of ["active", "resolving", "seeding"]) {
    const id = "00000000000000c0" + reqState[0];
    tasksById.set(id, mkTask(id, { state: reqState, dir: "/downloads/" + reqState }));
    detailMod.open(id);
    await flushMicrotasks();
    const lockedResumeCb = findNode(detailMount, (n) => n.id === "detail-relocate-auto-resume");
    assert.equal(lockedResumeCb.checked, true, reqState + " task must lock auto-resume checked");
    assert.equal(lockedResumeCb.disabled, true, reqState + " task must disable auto-resume checkbox");
    // Even if programmatically toggled, handler and submit enforce auto_resume: true, resume: true (never hitting 409).
    lockedResumeCb.checked = false;
    await lockedResumeCb.dispatch("change");
    assert.equal(lockedResumeCb.checked, true, reqState + " task change handler must keep auto-resume checked");
    const reqDirInput = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
    const reqForm = findNode(detailMount, (n) => n.classList.contains("detail-relocate-form"));
    reqDirInput.value = "/mnt/relocated/" + reqState;
    await reqDirInput.dispatch("input");
    locationCalls.length = 0;
    await reqForm.dispatch("submit");
    await flushMicrotasks();
    assert.equal(locationCalls.length, 1, reqState + " task relocate must submit");
    assert.deepEqual(locationCalls[0].body, {
      dir: "/mnt/relocated/" + reqState,
      move_files: false,
      auto_resume: true,
      resume: true,
    });
    assert.equal(findNode(detailMount, (n) => n.classList.contains("alert")), null, reqState + " task must not trigger HTTP 409 alert");
  }

  tasksById.set("00000000000000c1", mkTask("00000000000000c1", { state: "seeding", dir: "/downloads/seed" }));
  detailMod.open("00000000000000c1");
  await flushMicrotasks();
  const card = findNode(detailMount, (n) => n.getAttribute("data-detail-relocate") === "true");
  assert.ok(card, "expected relocate card on overview tab");
  let dirInput = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
  let moveCb = findNode(detailMount, (n) => n.id === "detail-relocate-move-files");
  let resumeCb = findNode(detailMount, (n) => n.id === "detail-relocate-auto-resume");
  let submitBtn = findNode(detailMount, (n) => n.getAttribute("data-detail-relocate-submit") === "true");
  let form = findNode(card, (n) => n.tagName === "FORM");
  assert.equal(dirInput.value, "/downloads/seed");
  assert.equal(moveCb.checked, false);
  assert.equal(resumeCb.checked, true);
  assert.equal(resumeCb.disabled, true);
  assert.equal(submitBtn.disabled, false);

  // Focus & dirty guards pause polling refresh.
  const tickBefore = taskGetCount;
  activeElement = dirInput;
  for (const fn of intervals.values()) fn();
  await flushMicrotasks();
  assert.equal(taskGetCount, tickBefore, "polling must pause while #detail-relocate-dir is focused");

  activeElement = null;
  dirInput.value = "  /mnt/archive/seed  ";
  await dirInput.dispatch("input");
  for (const fn of intervals.values()) fn();
  await flushMicrotasks();
  assert.equal(taskGetCount, tickBefore, "polling must pause while relocate dir draft is dirty");

  toasts.length = 0;
  locationCalls.length = 0;
  const refreshBefore = refreshAllCount;
  await form.dispatch("submit");
  await flushMicrotasks();
  assert.equal(locationCalls.length, 1);
  assert.equal(locationCalls[0].url, "/kakera/api/v1/tasks/00000000000000c1/location");
  assert.deepEqual(locationCalls[0].body, {
    dir: "/mnt/archive/seed",
    move_files: false,
    auto_resume: true,
    resume: true,
  });
  assert.ok(toasts.some((x) => x.key === "toast.relocateSuccess"), "expected relocateSuccess toast");
  assert.ok(refreshAllCount > refreshBefore, "expected refreshAll after relocate");
  assert.equal(findNode(detailMount, (n) => n.id === "detail-relocate-dir").value, "/mnt/archive/seed");

  // Paused task allows toggling resumeCb off -> move_files: true, auto_resume: false, resume: false.
  tasksById.set("00000000000000c2", mkTask("00000000000000c2", { state: "paused", dir: "/downloads/paused" }));
  detailMod.open("00000000000000c2");
  await flushMicrotasks();
  dirInput = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
  moveCb = findNode(detailMount, (n) => n.id === "detail-relocate-move-files");
  resumeCb = findNode(detailMount, (n) => n.id === "detail-relocate-auto-resume");
  form = findNode(detailMount, (n) => n.classList.contains("detail-relocate-form"));
  assert.equal(resumeCb.disabled, false, "paused task must allow toggling auto-resume");
  dirInput.value = "/mnt/archive/moved";
  await dirInput.dispatch("input");
  moveCb.checked = true;
  await moveCb.dispatch("change");
  resumeCb.checked = false;
  await resumeCb.dispatch("change");
  locationCalls.length = 0;
  await form.dispatch("submit");
  await flushMicrotasks();
  assert.equal(locationCalls.length, 1);
  assert.deepEqual(locationCalls[0].body, {
    dir: "/mnt/archive/moved",
    move_files: true,
    auto_resume: false,
    resume: false,
  });
  assert.equal(tasksById.get("00000000000000c2").state, "paused", "paused task relocated with resume: false must stay paused");

  // Empty/whitespace dir disables submit and programmatic submit shows emptyDir alert without API call.
  dirInput = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
  submitBtn = findNode(detailMount, (n) => n.getAttribute("data-detail-relocate-submit") === "true");
  form = findNode(detailMount, (n) => n.classList.contains("detail-relocate-form"));
  dirInput.value = "   ";
  await dirInput.dispatch("input");
  assert.equal(submitBtn.disabled, true, "blank dir must disable relocate submit");
  locationCalls.length = 0;
  await form.dispatch("submit");
  await flushMicrotasks();
  assert.equal(locationCalls.length, 0, "blank dir submit must not call /location");
  const emptyAlert = findNode(detailMount, (n) => n.classList.contains("alert") && n.getAttribute("role") === "alert");
  assert.ok(emptyAlert && collectText(emptyAlert).includes("Please enter a target directory path."), "expected emptyDir inline alert");

  // 4) Blocked states lock all relocate inputs and ignore submit.
  for (const st of ["finalizing", "verifying", "removed"]) {
    const id = "00000000000000d" + st[0];
    tasksById.set(id, mkTask(id, { state: st, dir: "/downloads/locked" }));
    detailMod.open(id);
    await flushMicrotasks();
    const lockedCard = findNode(detailMount, (n) => n.getAttribute("data-detail-relocate") === "true");
    assert.ok(lockedCard, "expected relocate card in blocked state " + st);
    assert.ok(findNode(lockedCard, (n) => n.classList.contains("detail-notice")), "expected locked notice for " + st);
    assert.equal(findNode(lockedCard, (n) => n.id === "detail-relocate-dir").disabled, true);
    assert.equal(findNode(lockedCard, (n) => n.id === "detail-relocate-move-files").disabled, true);
    assert.equal(findNode(lockedCard, (n) => n.id === "detail-relocate-auto-resume").disabled, true);
    assert.equal(findNode(lockedCard, (n) => n.getAttribute("data-detail-relocate-submit") === "true").disabled, true);
    locationCalls.length = 0;
    await findNode(lockedCard, (n) => n.tagName === "FORM").dispatch("submit");
    await flushMicrotasks();
    assert.equal(locationCalls.length, 0, "blocked state " + st + " must not call /location");
  }

  // 5) Error banner renders server error safely via textContent and preserves draft dir for retry.
  tasksById.set("00000000000000e1", mkTask("00000000000000e1", { state: "error", dir: "/downloads/old" }));
  detailMod.open("00000000000000e1");
  await flushMicrotasks();
  dirInput = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
  form = findNode(detailMount, (n) => n.classList.contains("detail-relocate-form"));
  dirInput.value = "/bad/<img onerror=alert(1)>";
  await dirInput.dispatch("input");
  toasts.length = 0;
  locationHandler = async () => { throw new Error("disk <script>boom</script>"); };
  await form.dispatch("submit");
  await flushMicrotasks();
  locationHandler = null;
  const errAlert = findNode(detailMount, (n) => n.classList.contains("alert") && n.getAttribute("role") === "alert");
  assert.ok(errAlert, "expected inline relocate error alert");
  assert.ok(collectText(errAlert).includes("disk <script>boom</script>"), "error alert must render message via textContent");
  assert.ok(toasts.some((x) => x.key === "toast.relocateFailed" && x.msg.includes("disk <script>boom</script>")));
  assert.equal(findNode(detailMount, (n) => n.id === "detail-relocate-dir").value, "/bad/<img onerror=alert(1)>", "failed relocate must preserve user draft dir");
  assert.equal(findNode(detailMount, (n) => n.getAttribute("data-detail-relocate-submit") === "true").disabled, false, "submit button must re-enable after error");

  // 6) drawerEpoch guard ignores stale in-flight POST /location responses after task switch / close-reopen (ABA).
  tasksById.set("00000000000000f1", mkTask("00000000000000f1", { state: "paused", dir: "/dir/a" }));
  tasksById.set("00000000000000f2", mkTask("00000000000000f2", { state: "paused", dir: "/dir/b" }));
  detailMod.open("00000000000000f1");
  await flushMicrotasks();

  let resolveSlowA;
  locationHandler = () => new Promise((resolve) => { resolveSlowA = resolve; });
  dirInput = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
  form = findNode(detailMount, (n) => n.classList.contains("detail-relocate-form"));
  dirInput.value = "/dir/a-stale";
  await dirInput.dispatch("input");
  const slowSubmitPromise = form.dispatch("submit");
  await flushMicrotasks();
  assert.equal(findNode(detailMount, (n) => n.getAttribute("data-detail-relocate-submit") === "true").disabled, true, "submit must stay disabled while relocate in-flight");

  // Switch A -> B -> A while slow POST from first A epoch is still pending.
  detailMod.open("00000000000000f2");
  await flushMicrotasks();
  detailMod.open("00000000000000f1");
  await flushMicrotasks();
  dirInput = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
  dirInput.value = "/dir/a-fresh";
  await dirInput.dispatch("input");

  // Now settle stale first-epoch request; fresh ABA draft must NOT be overwritten.
  resolveSlowA(Object.assign({}, tasksById.get("00000000000000f1"), { dir: "/dir/a-stale" }));
  await slowSubmitPromise;
  await flushMicrotasks();
  assert.equal(findNode(detailMount, (n) => n.id === "detail-relocate-dir").value, "/dir/a-fresh", "stale epoch resolve must not overwrite reopened drawer draft");

  // Repeat ABA check for stale rejection (must not show error banner on reopened drawer).
  let rejectSlowA;
  locationHandler = () => new Promise((_resolve, reject) => { rejectSlowA = reject; });
  form = findNode(detailMount, (n) => n.classList.contains("detail-relocate-form"));
  const slowRejectPromise = form.dispatch("submit");
  await flushMicrotasks();
  detailMod.close();
  detailMod.open("00000000000000f1");
  await flushMicrotasks();
  rejectSlowA(new Error("stale failure"));
  await slowRejectPromise;
  await flushMicrotasks();
  assert.equal(findNode(detailMount, (n) => n.classList.contains("alert")), null, "stale epoch rejection must not render alert in reopened drawer");

  detailMod.close();
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

const historicalDebtRuntimeNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

function matchesSimpleSelector(el, sel) {
  const s = String(sel || "").trim();
  if (!s) return false;
  const attrMatch = s.match(/^\[([^=\]]+)="([^"]*)"\]$/);
  if (attrMatch) return el.getAttribute(attrMatch[1]) === attrMatch[2];
  if (s.startsWith("#")) return el.id === s.slice(1);
  if (s.startsWith(".")) return el.classList.contains(s.slice(1));
  return el.tagName === s.toUpperCase();
}

function makeFakeNode(tag) {
  const attrs = new Map();
  const classSet = new Set();
  const node = {
    tagName: String(tag || "DIV").toUpperCase(),
    nodeType: 1,
    _connectedRoot: false,
    id: "",
    type: "",
    name: "",
    value: "",
    checked: false,
    disabled: false,
    hidden: false,
    textContent: "",
    style: (() => {
      const props = new Map();
      return {
        setProperty(k, v) { props.set(String(k), String(v)); },
        getPropertyValue(k) { return props.has(String(k)) ? props.get(String(k)) : ""; },
        removeProperty(k) { const prev = props.get(String(k)) || ""; props.delete(String(k)); return prev; },
      };
    })(),
    children: [],
    parentNode: null,
    listeners: {},
    get isConnected() {
      let cur = node;
      while (cur) {
        if (cur._connectedRoot) return true;
        cur = cur.parentNode || null;
      }
      return false;
    },
    closest(selector) {
      const parts = String(selector || "").split(",").map((p) => p.trim()).filter(Boolean);
      let cur = node;
      while (cur) {
        for (const p of parts) {
          if (matchesSimpleSelector(cur, p)) return cur;
        }
        cur = cur.parentNode || null;
      }
      return null;
    },
    get innerHTML() { throw new Error("unexpected innerHTML read"); },
    set innerHTML(_v) { throw new Error("forbidden innerHTML write"); },
    get className() { return Array.from(classSet).join(" "); },
    set className(v) {
      classSet.clear();
      for (const tok of String(v || "").split(/\s+/)) if (tok) classSet.add(tok);
    },
    classList: {
      add(...xs) { for (const x of xs) if (x) classSet.add(x); },
      remove(...xs) { for (const x of xs) classSet.delete(x); },
      toggle(x, force) {
        if (force === undefined) {
          if (classSet.has(x)) { classSet.delete(x); return false; }
          classSet.add(x);
          return true;
        }
        if (force) classSet.add(x); else classSet.delete(x);
        return Boolean(force);
      },
      contains(x) { return classSet.has(x); },
    },
    setAttribute(k, v) {
      attrs.set(k, String(v));
      if (k === "id") node.id = String(v);
      if (k === "class") node.className = String(v);
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    appendChild(ch) {
      if (!ch) return ch;
      if (ch.nodeType === 11 && Array.isArray(ch.children)) {
        for (const sub of ch.children.slice()) node.appendChild(sub);
        return ch;
      }
      ch.parentNode = node;
      node.children.push(ch);
      return ch;
    },
    append(...items) { for (const it of items) node.appendChild(it); },
    removeChild(ch) {
      const idx = node.children.indexOf(ch);
      if (idx >= 0) {
        node.children.splice(idx, 1);
        ch.parentNode = null;
      }
      return ch;
    },
    replaceChildren(...items) {
      for (const ch of node.children) ch.parentNode = null;
      node.children = [];
      for (const it of items) node.appendChild(it);
    },
    addEventListener(ev, fn) {
      if (!node.listeners[ev]) node.listeners[ev] = [];
      node.listeners[ev].push(fn);
    },
    dispatch(ev, evtObj) {
      const list = (node.listeners[ev] || []).slice();
      const event = evtObj || { preventDefault() {}, stopPropagation() {}, target: node };
      const results = [];
      for (const fn of list) results.push(fn(event));
      return Promise.all(results);
    },
    querySelector(sel) {
      if (sel.startsWith("#")) return findNode(node, (n) => n.id === sel.slice(1));
      if (sel.startsWith(".")) return findNode(node, (n) => n.classList.contains(sel.slice(1)));
      return findNode(node, (n) => n.tagName === sel.toUpperCase());
    },
    querySelectorAll(sel) {
      if (sel.startsWith(".")) return findAllNodes(node, (n) => n.classList.contains(sel.slice(1)));
      return findAllNodes(node, (n) => n.tagName === sel.toUpperCase());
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

function findAllNodes(root, pred, out = []) {
  if (!root) return out;
  if (pred(root)) out.push(root);
  for (const ch of root.children || []) findAllNodes(ch, pred, out);
  return out;
}

function collectText(root) {
  if (!root) return "";
  let s = root.textContent ? String(root.textContent) : "";
  for (const ch of root.children || []) s += " " + collectText(ch);
  return s;
}

function formatTemplate(tpl, params) {
  let out = String(tpl || "");
  if (params && typeof params === "object") {
    for (const [k, v] of Object.entries(params)) {
      out = out.replaceAll("{" + k + "}", String(v));
    }
  }
  return out;
}

async function flushMicrotasks() {
  for (let i = 0; i < 6; i++) await Promise.resolve();
  await new Promise((r) => setTimeout(r, 15));
}

async function main() {
  const detailMount = makeFakeNode("div");
  detailMount.id = "detail-drawer-mount";
  detailMount._connectedRoot = true;
  const tasksMount = makeFakeNode("div");
  tasksMount.id = "tasks-mount";
  tasksMount._connectedRoot = true;
  let activeElement = null;
  const intervals = new Map();
  let nextIntervalId = 1;
  const registered = new Map();
  const busListeners = new Map();
  const toasts = [];

  const tasksById = new Map();
  const trackersById = new Map();
  const optionsById = new Map();
  let taskGetCount = 0;

  let nextTaskGetHandler = null;
  let nextLocationHandler = null;
  let nextFilesPatchHandler = null;
  let nextHotswapHandler = null;
  let nextReannounceHandler = null;
  let nextOptionsPatchHandler = null;
  let nextDeleteHandler = null;
  let nextSetCatHandler = null;
  let nextAddTagsHandler = null;
  let nextRemoveTagHandler = null;

  const t = (key, params, fallback) => formatTemplate(fallback !== undefined ? fallback : key, params);

  const ctx = {
    console,
    TextEncoder,
    TextDecoder,
    URL,
    URLSearchParams,
    encodeURIComponent,
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    setTimeout,
    clearTimeout,
    setInterval(fn) {
      const id = nextIntervalId++;
      intervals.set(id, fn);
      return id;
    },
    clearInterval(id) {
      intervals.delete(id);
    },
    document: {
      hidden: false,
      get activeElement() { return activeElement; },
      createElement: makeFakeNode,
      createDocumentFragment() {
        return {
          nodeType: 11,
          children: [],
          appendChild(c) { if (c) this.children.push(c); return c; },
          append(...items) { for (const it of items) this.appendChild(it); },
        };
      },
      getElementById(id) {
        if (id === "detail-drawer-mount") return detailMount;
        if (id === "tasks-mount") return tasksMount;
        return null;
      },
      addEventListener() {},
    },
  };
  ctx.globalThis = ctx;

  ctx.kakera = {
    t,
    i18nKey: (k) => k,
    renderMessage(desc) {
      if (!desc) return "";
      if (typeof desc === "string") return desc;
      return t(desc.key || "", desc.params || null, desc.fallback !== undefined ? desc.fallback : desc.key);
    },
    formatBytes: (n) => String(n) + " B",
    formatSpeed: (n) => String(n) + " B/s",
    formatETA: () => "--",
    formatTimestamp: (v) => String(v || "--"),
    formatProtocol: (p) => String(p || "bt"),
    normalizeProtocol: (p) => String(p || "bt"),
    formatState: (s) => String(s || "active"),
    formatErrorKind: (k) => String(k || ""),
    formatErrorDetail: (e) => String(e && e.message ? e.message : e || ""),
    deriveTaskName: (tk) => tk.name || tk.id,
    confirm: async () => ({ confirmed: true, deleteFiles: false }),
    toast(msg, kind) { toasts.push({ msg: String(msg), kind }); },
    showToast(key, params, kind, fallback) { toasts.push({ key, kind, msg: t(key, params, fallback) }); },
    showError(key, params, err, fallback) {
      const merged = Object.assign({ message: String(err && err.message ? err.message : err || "") }, params || {});
      toasts.push({ key, kind: "err", msg: t(key, merged, fallback) });
    },
    refreshAll: () => Promise.resolve(true),
    register(name, mod) { registered.set(name, mod); },
    state: {
      tasks: [],
      tasksTotal: 0,
      tasksById,
      capabilities: { apiV1: true, hasCategories: true, hasTags: true, hasBT: true, hasTrackers: true },
    },
    bus: {
      on(ev, fn) {
        if (!busListeners.has(ev)) busListeners.set(ev, []);
        busListeners.get(ev).push(fn);
        return () => {};
      },
      emit(ev, payload) {
        for (const fn of busListeners.get(ev) || []) fn(payload);
      },
    },
    taxonomy: {
      isAvailable: () => true,
      hasCategories: () => true,
      hasTags: () => true,
      getCategories: () => [{ name: "movies" }, { name: "anime" }, { name: "stale-cat" }],
      getTags: () => [{ name: "hd" }, { name: "4k" }, { name: "keep" }],
      parseTagInput: (raw) => ({ ok: true, tags: String(raw || "").split(",").map((s) => s.trim()).filter(Boolean) }),
      formatValidationError: () => "invalid tag",
      createCategoryBadge(name) {
        return makeFakeNode("span");
      },
      createTagChip(name, opts) {
        const chip = makeFakeNode("span");
        chip.className = "chip";
        chip.setAttribute("data-tag-chip", name);
        chip.appendChild(Object.assign(makeFakeNode("span"), { textContent: name }));
        if (opts && typeof opts.onRemove === "function") {
          const rm = makeFakeNode("button");
          rm.type = "button";
          rm.setAttribute("data-tag-remove", name);
          rm.addEventListener("click", () => opts.onRemove());
          chip.appendChild(rm);
        }
        return chip;
      },
      async setTaskCategory(id, cat) {
        if (nextSetCatHandler) return nextSetCatHandler(id, cat);
        const cur = tasksById.get(id);
        return Object.assign({}, cur, { category: cat || "" });
      },
      async removeTaskTag(id, tg) {
        if (nextRemoveTagHandler) return nextRemoveTagHandler(id, tg);
        const cur = tasksById.get(id);
        return Object.assign({}, cur, { tags: (cur.tags || []).filter((x) => x !== tg) });
      },
      async addTaskTags(id, tags) {
        if (nextAddTagsHandler) return nextAddTagsHandler(id, tags);
        const cur = tasksById.get(id);
        return Object.assign({}, cur, { tags: (cur.tags || []).concat(tags) });
      },
    },
    apiFetch: async (url, init) => {
      const method = (init && init.method) || "GET";
      if (method === "POST" && url.endsWith("/location")) {
        if (nextLocationHandler) return nextLocationHandler(url, init);
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/location".length));
        return Object.assign({}, tasksById.get(id), { dir: init && init.body ? init.body.dir : "/downloads" });
      }
      if (method === "PATCH" && url.endsWith("/files")) {
        if (nextFilesPatchHandler) return nextFilesPatchHandler(url, init);
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/files".length));
        return tasksById.get(id);
      }
      if (method === "POST" && url.endsWith("/hotswap")) {
        if (nextHotswapHandler) return nextHotswapHandler(url, init);
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/hotswap".length));
        return tasksById.get(id);
      }
      if (method === "POST" && url.endsWith("/reannounce")) {
        if (nextReannounceHandler) return nextReannounceHandler(url, init);
        return { status: "ok" };
      }
      if (method === "PATCH" && url.endsWith("/options")) {
        if (nextOptionsPatchHandler) return nextOptionsPatchHandler(url, init);
        return { effective: { split: 8 }, overrides: { split: 8 } };
      }
      if (method === "DELETE" && url.startsWith("/kakera/api/v1/tasks/")) {
        if (nextDeleteHandler) return nextDeleteHandler(url, init);
        return { status: "ok" };
      }
      if (url.endsWith("/options")) {
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/options".length));
        return optionsById.get(id) || { effective: { split: 4 }, overrides: {} };
      }
      if (url.endsWith("/trackers")) {
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/trackers".length));
        return { task_id: id, trackers: trackersById.get(id) || [] };
      }
      if (url.startsWith("/kakera/api/v1/tasks/")) {
        taskGetCount++;
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length));
        if (nextTaskGetHandler) {
          const fn = nextTaskGetHandler;
          return fn(id, url, init);
        }
        const tk = tasksById.get(id);
        if (!tk) throw Object.assign(new Error("not found"), { status: 404 });
        return tk;
      }
      return {};
    },
  };

  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "config-validators.js"), "utf8"), ctx, { filename: "js/config-validators.js" });
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "task-options.js"), "utf8"), ctx, { filename: "js/task-options.js" });
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "detail.js"), "utf8"), ctx, { filename: "js/detail.js" });
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "tasks.js"), "utf8"), ctx, { filename: "js/tasks.js" });

  const detailMod = registered.get("detail");
  const tasksMod = registered.get("tasks");
  assert.ok(detailMod && tasksMod, "detail and tasks modules must register");
  detailMod.mount();
  tasksMod.mount();

  function mkTask(id, overrides) {
    return Object.assign({
      id,
      name: "task-" + id,
      protocol: "bt",
      state: "active",
      dir: "/downloads",
      category: "movies",
      tags: ["hd", "keep"],
      uris: ["https://example.com/" + id + ".bin"],
      files: [
        { index: 0, path: "a.bin", length: 10000, completed_length: 9996, selected: true, priority: 0 },
        { index: 1, path: "b.bin", length: 10000, completed_length: 10000, selected: true, priority: 0 },
        { index: 2, path: "c.bin", length: 10000, completed_length: 0, selected: false, priority: 0 },
        { index: 3, path: "d.bin", length: 10000, completed_length: 5000, selected: true, priority: 0 },
      ],
      progress: { total_length: 10000, completed_length: 9996, uploaded_length: 0 },
      metrics: { download_speed: 100, upload_speed: 0, connections: 2, num_seeders: 1, verified_length: 0 },
    }, overrides || {});
  }

  // === Debt 3B: Incomplete byte progress capped at 99.9% in detail.js & tasks.js ===
  const tIncomplete = mkTask("0000000000000001");
  const tComplete = mkTask("0000000000000002", {
    state: "completed",
    progress: { total_length: 10000, completed_length: 10000, uploaded_length: 0 },
  });
  const tCompleteZero = mkTask("0000000000000003", {
    state: "completed",
    progress: { total_length: 0, completed_length: 0, uploaded_length: 0 },
  });
  const tVerifying9996 = mkTask("0000000000000004", {
    state: "verifying",
    progress: { total_length: 10000, completed_length: 10000, uploaded_length: 0 },
    metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0, verified_length: 9996 },
  });
  const tVerifyingFull = mkTask("0000000000000005", {
    state: "verifying",
    progress: { total_length: 10000, completed_length: 10000, uploaded_length: 0 },
    metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0, verified_length: 10000 },
  });
  for (const tk of [tIncomplete, tComplete, tCompleteZero, tVerifying9996, tVerifyingFull]) {
    tasksById.set(tk.id, tk);
  }
  ctx.kakera.state.tasks = [tIncomplete, tComplete, tCompleteZero, tVerifying9996, tVerifyingFull];
  ctx.kakera.state.tasksTotal = ctx.kakera.state.tasks.length;
  tasksMod.onStateChange(ctx.kakera.state);

  function taskCard(id) {
    return findNode(tasksMount, (n) => n.getAttribute("data-task-id") === id);
  }
  assert.equal(findNode(taskCard(tIncomplete.id), (n) => n.classList.contains("task-progress-pct")).textContent, "99.9%");
  assert.equal(findNode(taskCard(tIncomplete.id), (n) => n.classList.contains("progress-fill")).style.width, "99.90%");
  assert.equal(findNode(taskCard(tComplete.id), (n) => n.classList.contains("task-progress-pct")).textContent, "100%");
  assert.equal(findNode(taskCard(tComplete.id), (n) => n.classList.contains("progress-fill")).style.width, "100.00%");
  assert.equal(findNode(taskCard(tCompleteZero.id), (n) => n.classList.contains("task-progress-pct")).textContent, "100%");
  assert.equal(findNode(taskCard(tVerifying9996.id), (n) => n.classList.contains("task-progress-pct")).textContent, "99.9%");
  assert.ok(collectText(findNode(taskCard(tVerifying9996.id), (n) => n.classList.contains("task-meta-verifying"))).includes("(99.9%)"));
  assert.equal(findNode(taskCard(tVerifyingFull.id), (n) => n.classList.contains("task-progress-pct")).textContent, "100%");
  assert.ok(collectText(findNode(taskCard(tVerifyingFull.id), (n) => n.classList.contains("task-meta-verifying"))).includes("(100%)"));

  // Live SSE progress update in tasks.js caps 99.99% at 99.9% and shows 100% when complete.
  ctx.kakera.bus.emit("task:progress", {
    task_id: tIncomplete.id,
    progress: { total_length: 10000, completed_length: 9999 },
    metrics: { download_speed: 50, upload_speed: 0, connections: 1 },
  });
  assert.equal(findNode(taskCard(tIncomplete.id), (n) => n.classList.contains("task-progress-pct")).textContent, "99.9%");
  assert.equal(findNode(taskCard(tIncomplete.id), (n) => n.classList.contains("progress-fill")).style.width, "99.90%");
  ctx.kakera.bus.emit("task:progress", {
    task_id: tIncomplete.id,
    progress: { total_length: 10000, completed_length: 10000 },
    metrics: { download_speed: 0, upload_speed: 0, connections: 0 },
  });
  assert.equal(findNode(taskCard(tIncomplete.id), (n) => n.classList.contains("task-progress-pct")).textContent, "100%");
  assert.equal(findNode(taskCard(tIncomplete.id), (n) => n.classList.contains("progress-fill")).style.width, "100.00%");

  // detail.js overview bar + verifying text + files tab cells cap 99.96% at 99.9%.
  detailMod.open(tIncomplete.id);
  await flushMicrotasks();
  assert.equal(findNode(detailMount, (n) => n.classList.contains("progress-fill")).style.width, "99.90%");
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
  await flushMicrotasks();
  const fileRows = findAllNodes(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "TR");
  assert.deepEqual(
    fileRows.map((tr) => tr.children[3].textContent),
    ["99.9%", "100%", "0%", "50.0%"],
    "detail.js Files tab must cap 99.96% at 99.9% and render exact 100%/0%/50.0%"
  );

  detailMod.open(tVerifying9996.id);
  await flushMicrotasks();
  assert.ok(collectText(detailMount).includes("(99.9%)"), "detail.js verifying hint must cap 99.96% at 99.9%");
  detailMod.open(tVerifyingFull.id);
  await flushMicrotasks();
  assert.ok(collectText(detailMount).includes("(100%)"), "detail.js verifying hint must render 100% when complete");

  // === Debt 3C: Overview focus preservation during 2s polling refresh ===
  detailMod.open(tIncomplete.id);
  await flushMicrotasks();
  const focusTargets = [
    findNode(detailMount, (n) => n.id === "detail-category-select"),
    findNode(detailMount, (n) => n.id === "detail-tag-input"),
    findNode(detailMount, (n) => n.id === "detail-relocate-dir"),
    findNode(detailMount, (n) => n.id === "detail-relocate-move-files"),
    findNode(detailMount, (n) => n.id === "detail-relocate-auto-resume"),
    findNode(detailMount, (n) => n.getAttribute("data-detail-relocate-submit") === "true"),
    findNode(detailMount, (n) => n.getAttribute("data-tag-remove") === "hd"),
  ];
  for (const el of focusTargets) {
    assert.ok(el, "expected interactive focus target on Overview tab");
    const before = taskGetCount;
    activeElement = el;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(taskGetCount, before, "polling must pause when focus is on " + (el.id || el.getAttribute("data-detail-relocate-submit") || el.getAttribute("data-tag-remove")));
  }
  const beforeUnfocused = taskGetCount;
  activeElement = null;
  for (const fn of intervals.values()) fn();
  await flushMicrotasks();
  assert.ok(taskGetCount > beforeUnfocused, "polling must resume once overview inputs lose focus");

  // === Debt 3A: Stale drawerEpoch / task-switch ABA guards across all remaining async mutations ===
  const taskA = mkTask("00000000000000a1", { name: "TaskA", category: "movies", tags: ["hd", "keep"] });
  const taskB = mkTask("00000000000000b1", { name: "TaskB", category: "anime", tags: ["4k"] });
  tasksById.set(taskA.id, taskA);
  tasksById.set(taskB.id, taskB);
  trackersById.set(taskA.id, [{ tier: 0, url: "http://t.example/a", status: "working", announce_success: true }]);
  trackersById.set(taskB.id, [{ tier: 0, url: "http://t.example/b", status: "working", announce_success: true }]);
  optionsById.set(taskA.id, { effective: { split: 4 }, overrides: {} });
  optionsById.set(taskB.id, { effective: { split: 4 }, overrides: {} });

  // 3A-1: Taxonomy setTaskCategory stale resolve must not overwrite reopened drawer's category.
  detailMod.open(taskA.id);
  await flushMicrotasks();
  let resolveCat;
  nextSetCatHandler = () => new Promise((r) => { resolveCat = r; });
  const catSel = findNode(detailMount, (n) => n.id === "detail-category-select");
  catSel.value = "stale-cat";
  const catP = catSel.dispatch("change");
  await flushMicrotasks();
  detailMod.open(taskB.id);
  await flushMicrotasks();
  detailMod.open(taskA.id);
  await flushMicrotasks();
  resolveCat(Object.assign({}, taskA, { category: "stale-cat" }));
  await catP;
  await flushMicrotasks();
  nextSetCatHandler = null;
  assert.equal(findNode(detailMount, (n) => n.id === "detail-category-select").value, "movies", "stale setTaskCategory must not overwrite reopened drawer");

  // 3A-2: Taxonomy addTaskTags stale resolve must not wipe fresh tagInput draft.
  let resolveAddTag;
  nextAddTagsHandler = () => new Promise((r) => { resolveAddTag = r; });
  const tagInp = findNode(detailMount, (n) => n.id === "detail-tag-input");
  tagInp.value = "old-tag";
  tagInp.dispatch("input");
  const addTagP = tagInp.dispatch("keydown", { key: "Enter", preventDefault() {} });
  await flushMicrotasks();
  detailMod.open(taskB.id);
  await flushMicrotasks();
  detailMod.open(taskA.id);
  await flushMicrotasks();
  const freshTagInp = findNode(detailMount, (n) => n.id === "detail-tag-input");
  freshTagInp.value = "fresh-draft";
  freshTagInp.dispatch("input");
  resolveAddTag(Object.assign({}, taskA, { tags: ["hd", "keep", "old-tag"] }));
  await addTagP;
  await flushMicrotasks();
  nextAddTagsHandler = null;
  assert.equal(findNode(detailMount, (n) => n.id === "detail-tag-input").value, "fresh-draft", "stale addTaskTags must not clear reopened drawer tagInput");

  // 3A-3: Taxonomy removeTaskTag stale resolve must not overwrite reopened drawer's tags.
  let resolveRmTag;
  nextRemoveTagHandler = () => new Promise((r) => { resolveRmTag = r; });
  const rmBtn = findNode(detailMount, (n) => n.getAttribute("data-tag-remove") === "hd");
  const rmTagP = rmBtn.dispatch("click");
  await flushMicrotasks();
  detailMod.open(taskB.id);
  await flushMicrotasks();
  detailMod.open(taskA.id);
  await flushMicrotasks();
  resolveRmTag(Object.assign({}, taskA, { tags: [] }));
  await rmTagP;
  await flushMicrotasks();
  nextRemoveTagHandler = null;
  assert.ok(findNode(detailMount, (n) => n.getAttribute("data-tag-chip") === "hd"), "stale removeTaskTag must not wipe reopened drawer tag chips");

  // 3A-4: Files tab Apply & priority PATCH stale responses must not clobber reopened drawer or stick filesSaving.
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
  await flushMicrotasks();
  const firstCb = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.type === "checkbox");
  firstCb.checked = false;
  firstCb.dispatch("change");
  let resolveFilesApply;
  nextFilesPatchHandler = () => new Promise((r) => { resolveFilesApply = r; });
  const applyBtn = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Apply File Selection");
  const filesApplyP = applyBtn.dispatch("click");
  await flushMicrotasks();
  detailMod.open(taskB.id);
  await flushMicrotasks();
  detailMod.open(taskA.id);
  await flushMicrotasks();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
  await flushMicrotasks();
  const freshCb = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.type === "checkbox");
  assert.equal(freshCb.disabled, false, "switching back after in-flight filesSaving must reset filesSaving");
  freshCb.checked = false;
  freshCb.dispatch("change");
  resolveFilesApply(taskA);
  await filesApplyP;
  await flushMicrotasks();
  nextFilesPatchHandler = null;
  const afterStaleCb = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.type === "checkbox");
  assert.equal(afterStaleCb.checked, false, "stale files PATCH must not clear fresh filesDirty selection");

  let resolvePrio;
  nextFilesPatchHandler = () => new Promise((r) => { resolvePrio = r; });
  const prioSel = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "SELECT");
  prioSel.value = "2";
  const prioP = prioSel.dispatch("change");
  await flushMicrotasks();
  detailMod.open(taskB.id);
  await flushMicrotasks();
  detailMod.open(taskA.id);
  await flushMicrotasks();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
  await flushMicrotasks();
  resolvePrio(Object.assign({}, taskA, { files: taskA.files.map((f, idx) => idx === 0 ? Object.assign({}, f, { priority: 2 }) : f) }));
  await prioP;
  await flushMicrotasks();
  nextFilesPatchHandler = null;
  const freshPrioSel = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "SELECT");
  assert.equal(freshPrioSel.value, "0", "stale priority PATCH must not overwrite reopened drawer");

  // 3A-5: Hot-Swap stale resolve & reject must not clobber fresh draft or show stale alert.
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "uris").dispatch("click");
  await flushMicrotasks();
  let rejectHotSwap;
  nextHotswapHandler = () => new Promise((_r, rej) => { rejectHotSwap = rej; });
  const hsInp = findNode(detailMount, (n) => n.id === "detail-hotswap-uris");
  hsInp.value = "https://stale.example/a.bin";
  hsInp.dispatch("input");
  const hsForm = findNode(detailMount, (n) => n.classList.contains("detail-hotswap-form"));
  const hsP = hsForm.dispatch("submit");
  await flushMicrotasks();
  detailMod.open(taskB.id);
  await flushMicrotasks();
  detailMod.open(taskA.id);
  await flushMicrotasks();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "uris").dispatch("click");
  await flushMicrotasks();
  const freshHsInp = findNode(detailMount, (n) => n.id === "detail-hotswap-uris");
  assert.equal(freshHsInp.disabled, false, "switching back after in-flight hotswapSaving must reset hotswapSaving");
  freshHsInp.value = "https://fresh.example/a.bin";
  freshHsInp.dispatch("input");
  rejectHotSwap(new Error("stale hotswap failure"));
  await hsP;
  await flushMicrotasks();
  nextHotswapHandler = null;
  assert.equal(findNode(detailMount, (n) => n.id === "detail-hotswap-uris").value, "https://fresh.example/a.bin");
  assert.equal(findNode(detailMount, (n) => n.classList.contains("alert")), null, "stale hotswap rejection must not render alert in reopened drawer");

  // 3A-6: Reannounce stale resolve must not leave Task B disabled or trigger stale reload on reopened Task A.
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "trackers").dispatch("click");
  await flushMicrotasks();
  let resolveReann;
  nextReannounceHandler = () => new Promise((r) => { resolveReann = r; });
  const reannBtn = findNode(detailMount, (n) => n.getAttribute("data-detail-reannounce") === "true");
  const reannP = reannBtn.dispatch("click");
  await flushMicrotasks();
  detailMod.open(taskB.id);
  await flushMicrotasks();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "trackers").dispatch("click");
  await flushMicrotasks();
  assert.equal(findNode(detailMount, (n) => n.getAttribute("data-detail-reannounce") === "true").disabled, false, "Task B reannounce button must not stay disabled");
  const getsBeforeStaleReann = taskGetCount;
  resolveReann({ status: "ok" });
  await reannP;
  await flushMicrotasks();
  nextReannounceHandler = null;
  assert.equal(taskGetCount, getsBeforeStaleReann, "stale reannounce resolve must not trigger loadTaskDetail on Task B");

  // 3A-7: Options PATCH stale resolve must not wipe reopened drawer draft or optionsEffective.
  detailMod.open(taskA.id);
  await flushMicrotasks();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "options").dispatch("click");
  await flushMicrotasks();
  let resolveOpts;
  nextOptionsPatchHandler = () => new Promise((r) => { resolveOpts = r; });
  const splitInp = findNode(detailMount, (n) => n.id === "detail-opt-split");
  splitInp.value = "8";
  splitInp.dispatch("input");
  const optForm = findNode(detailMount, (n) => n.classList.contains("detail-options-form"));
  const optP = optForm.dispatch("submit");
  await flushMicrotasks();
  detailMod.open(taskB.id);
  await flushMicrotasks();
  detailMod.open(taskA.id);
  await flushMicrotasks();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "options").dispatch("click");
  await flushMicrotasks();
  const freshSplitInp = findNode(detailMount, (n) => n.id === "detail-opt-split");
  assert.equal(freshSplitInp.disabled, false, "switching back after in-flight optionsSaving must reset optionsSaving");
  freshSplitInp.value = "12";
  freshSplitInp.dispatch("input");
  resolveOpts({ effective: { split: 8 }, overrides: { split: 8 } });
  await optP;
  await flushMicrotasks();
  nextOptionsPatchHandler = null;
  assert.equal(findNode(detailMount, (n) => n.id === "detail-opt-split").value, "12", "stale options PATCH must not overwrite reopened drawer draft");

  // 3A-8: runDetailAction purge on Task A while switched to Task B must NOT close Task B's drawer.
  detailMod.open(taskA.id);
  await flushMicrotasks();
  let resolvePurge;
  nextDeleteHandler = () => new Promise((r) => { resolvePurge = r; });
  const purgeBtn = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Purge");
  const purgeP = purgeBtn.dispatch("click");
  await flushMicrotasks();
  detailMod.open(taskB.id);
  await flushMicrotasks();
  resolvePurge({ status: "ok" });
  await purgeP;
  await flushMicrotasks();
  nextDeleteHandler = null;
  assert.ok(findNode(detailMount, (n) => n.classList.contains("detail-title") && n.textContent === "TaskB"), "stale purge on Task A must not close Task B's drawer");

  // === W-1: In-flight loadTaskDetail & taxonomy:changed must NOT detach focused Overview inputs ===
  {
    const focusTask = mkTask("00000000000000w1", {
      name: "FocusTask",
      state: "active",
      dir: "/downloads/initial",
      metrics: { download_speed: 100, upload_speed: 0, connections: 2, num_seeders: 1, verified_length: 0 },
    });
    tasksById.set(focusTask.id, focusTask);
    detailMod.open(focusTask.id);
    await flushMicrotasks();

    // Start silent loadTaskDetail(true) BEFORE focusing #detail-relocate-dir.
    let resolveInFlightGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveInFlightGet = r; });
    activeElement = null;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(typeof resolveInFlightGet, "function", "expected timer tick to start in-flight GET");
    nextTaskGetHandler = null;

    // Now user focuses #detail-relocate-dir and types a draft path BEFORE GET resolves.
    const focusedDirInput = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
    assert.ok(focusedDirInput && focusedDirInput.isConnected, "dirInput must start connected");
    activeElement = focusedDirInput;
    focusedDirInput.value = "/mnt/typing-in-progress";
    await focusedDirInput.dispatch("input");

    // In-flight GET resolves with fresh metrics/speed while user is focused & typing.
    resolveInFlightGet(Object.assign({}, focusTask, {
      metrics: { download_speed: 9876, upload_speed: 0, connections: 5, num_seeders: 1, verified_length: 0 },
    }));
    await flushMicrotasks();
    assert.equal(focusedDirInput.isConnected, true, "W-1: in-flight loadTaskDetail(true) must NOT detach focused #detail-relocate-dir");
    assert.equal(focusedDirInput.value, "/mnt/typing-in-progress", "W-1: typed draft must remain intact");

    // taxonomy:changed fires while user is still focused in #detail-relocate-dir.
    ctx.kakera.bus.emit("taxonomy:changed", {});
    await flushMicrotasks();
    assert.equal(focusedDirInput.isConnected, true, "W-1: taxonomy:changed must NOT detach focused #detail-relocate-dir");
    assert.equal(focusedDirInput.value, "/mnt/typing-in-progress", "W-1: draft must remain intact after taxonomy:changed");

    // Once focus leaves, next safe timer cycle flushes deferred update WITHOUT losing draft dir.
    activeElement = null;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.ok(collectText(detailMount).includes("9876 B/s"), "W-1: deferred task update should render once focus leaves");
    assert.equal(findNode(detailMount, (n) => n.id === "detail-relocate-dir").value, "/mnt/typing-in-progress", "W-1: deferred render must preserve dirty relocate draft");

    // taxonomy:changed while focused in #detail-tag-input also keeps input connected.
    const focusedTagInput = findNode(detailMount, (n) => n.id === "detail-tag-input");
    assert.ok(focusedTagInput && focusedTagInput.isConnected, "tagInput must be connected");
    activeElement = focusedTagInput;
    focusedTagInput.value = "wip-tag";
    await focusedTagInput.dispatch("input");
    ctx.kakera.bus.emit("taxonomy:changed", {});
    await flushMicrotasks();
    assert.equal(focusedTagInput.isConnected, true, "W-1: taxonomy:changed must NOT detach focused #detail-tag-input");
    activeElement = null;

    // Initial openDrawer loadTaskDetail(false) resolving while user already focused cached DOM input.
    const cachedTask = mkTask("00000000000000w1b", { name: "CachedTask", state: "active", dir: "/downloads/cached" });
    tasksById.set(cachedTask.id, cachedTask);
    let resolveInitialGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveInitialGet = r; });
    detailMod.open(cachedTask.id);
    await flushMicrotasks();
    assert.equal(typeof resolveInitialGet, "function", "expected openDrawer to start initial GET");
    nextTaskGetHandler = null;
    const cachedDirInput = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
    assert.ok(cachedDirInput && cachedDirInput.isConnected, "cached dirInput must be connected");
    activeElement = cachedDirInput;
    cachedDirInput.value = "/mnt/typed-early";
    await cachedDirInput.dispatch("input");
    resolveInitialGet(Object.assign({}, cachedTask, { metrics: { download_speed: 4321, upload_speed: 0, connections: 3, num_seeders: 1, verified_length: 0 } }));
    await flushMicrotasks();
    assert.equal(cachedDirInput.isConnected, true, "W-1: initial openDrawer GET must NOT detach focused #detail-relocate-dir");
    assert.equal(cachedDirInput.value, "/mnt/typed-early");
    activeElement = null;

    // While relocateSaving is active, in-flight GET & taxonomy:changed must NOT replace DOM mid-save.
    let resolveSavingLoc;
    nextLocationHandler = () => new Promise((r) => { resolveSavingLoc = r; });
    let resolveGetDuringSave;
    nextTaskGetHandler = () => new Promise((r) => { resolveGetDuringSave = r; });
    // Start a GET before submitting relocate (timer fires while unfocused and non-dirty).
    const saveTask = mkTask("00000000000000w1c", { name: "SaveTask", state: "paused", dir: "/downloads/save" });
    tasksById.set(saveTask.id, saveTask);
    nextTaskGetHandler = null;
    detailMod.open(saveTask.id);
    await flushMicrotasks();
    nextTaskGetHandler = () => new Promise((r) => { resolveGetDuringSave = r; });
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(typeof resolveGetDuringSave, "function", "expected GET started before relocate submit");
    nextTaskGetHandler = null;
    const saveDirInp = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
    saveDirInp.value = "/mnt/saving";
    await saveDirInp.dispatch("input");
    const savingP = findNode(detailMount, (n) => n.classList.contains("detail-relocate-form")).dispatch("submit");
    await flushMicrotasks();
    const savingBtn = findNode(detailMount, (n) => n.getAttribute("data-detail-relocate-submit") === "true");
    assert.ok(savingBtn && savingBtn.isConnected && savingBtn.disabled, "submit button must be disabled while relocateSaving");
    resolveGetDuringSave(saveTask);
    ctx.kakera.bus.emit("taxonomy:changed", {});
    await flushMicrotasks();
    assert.equal(savingBtn.isConnected, true, "W-1: in-flight GET and taxonomy:changed must NOT replace DOM while relocateSaving");
    resolveSavingLoc(Object.assign({}, saveTask, { dir: "/mnt/saving" }));
    await savingP;
    await flushMicrotasks();
    nextLocationHandler = null;
  }

  // === W-2: Stale in-flight GET must NOT overwrite post-mutation state in all 6 handlers ===
  {
    const raceTask = mkTask("00000000000000w2", {
      name: "RaceTask",
      state: "active",
      category: "movies",
      tags: ["hd", "keep"],
      uris: ["https://old.example/a.bin"],
      files: [
        { index: 0, path: "a.bin", length: 10000, completed_length: 1000, selected: true, priority: 0 },
        { index: 1, path: "b.bin", length: 10000, completed_length: 1000, selected: true, priority: 0 },
      ],
    });
    tasksById.set(raceTask.id, raceTask);
    detailMod.open(raceTask.id);
    await flushMicrotasks();

    // W-2a: Stale GET resolves after POST /hotswap.
    let resolveStaleUrisGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveStaleUrisGet = r; });
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "uris").dispatch("click");
    await flushMicrotasks();
    assert.equal(typeof resolveStaleUrisGet, "function", "switching to URIs tab should start in-flight GET");
    nextTaskGetHandler = null;

    const hsTa = findNode(detailMount, (n) => n.id === "detail-hotswap-uris");
    hsTa.value = "https://fresh.example/a.bin";
    await hsTa.dispatch("input");
    nextHotswapHandler = async () => Object.assign({}, raceTask, { uris: ["https://fresh.example/a.bin"] });
    await findNode(detailMount, (n) => n.classList.contains("detail-hotswap-form")).dispatch("submit");
    await flushMicrotasks();
    nextHotswapHandler = null;
    assert.ok(collectText(detailMount).includes("https://fresh.example/a.bin"), "hotswap should render fresh URI");

    resolveStaleUrisGet(Object.assign({}, raceTask, { uris: ["https://old.example/a.bin"] }));
    await flushMicrotasks();
    assert.ok(collectText(detailMount).includes("https://fresh.example/a.bin"), "W-2: stale GET must NOT revert POST /hotswap URI");
    assert.equal(collectText(detailMount).includes("https://old.example/a.bin"), false, "W-2: stale old URI must NOT reappear");

    // W-2b: Stale GET resolves after PATCH /files (Apply File Selection).
    let resolveStaleFilesGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveStaleFilesGet = r; });
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
    await flushMicrotasks();
    assert.equal(typeof resolveStaleFilesGet, "function", "switching to Files tab should start in-flight GET");
    nextTaskGetHandler = null;

    const file0Cb = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.type === "checkbox");
    file0Cb.checked = false;
    await file0Cb.dispatch("change");
    const updatedFilesTask = Object.assign({}, raceTask, {
      files: [
        { index: 0, path: "a.bin", length: 10000, completed_length: 1000, selected: false, priority: 0 },
        { index: 1, path: "b.bin", length: 10000, completed_length: 1000, selected: true, priority: 0 },
      ],
    });
    nextFilesPatchHandler = async () => updatedFilesTask;
    await findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Apply File Selection").dispatch("click");
    await flushMicrotasks();
    nextFilesPatchHandler = null;
    assert.equal(findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.type === "checkbox").checked, false, "file 0 should be unchecked after apply");

    resolveStaleFilesGet(raceTask);
    await flushMicrotasks();
    assert.equal(findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.type === "checkbox").checked, false, "W-2: stale GET must NOT revert PATCH /files selection");

    // W-2c: Stale GET resolves after PATCH /files (priority change).
    let resolveStalePrioGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveStalePrioGet = r; });
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(typeof resolveStalePrioGet, "function", "timer tick on Files tab should start in-flight GET");
    nextTaskGetHandler = null;

    const prioSelRace = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "SELECT");
    prioSelRace.value = "2";
    nextFilesPatchHandler = async () => Object.assign({}, updatedFilesTask, {
      files: [
        { index: 0, path: "a.bin", length: 10000, completed_length: 1000, selected: false, priority: 2 },
        { index: 1, path: "b.bin", length: 10000, completed_length: 1000, selected: true, priority: 0 },
      ],
    });
    await prioSelRace.dispatch("change");
    await flushMicrotasks();
    nextFilesPatchHandler = null;
    resolveStalePrioGet(updatedFilesTask);
    await flushMicrotasks();
    assert.equal(findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "SELECT").value, "2", "W-2: stale GET must NOT revert file priority PATCH");

    // W-2d: Stale GET resolves after setTaskCategory, addTaskTags, removeTaskTag.
    let resolveStaleCatGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveStaleCatGet = r; });
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "overview").dispatch("click");
    await flushMicrotasks();
    nextTaskGetHandler = null;

    const catSelRace = findNode(detailMount, (n) => n.id === "detail-category-select");
    catSelRace.value = "anime";
    nextSetCatHandler = async () => Object.assign({}, raceTask, { category: "anime" });
    await catSelRace.dispatch("change");
    await flushMicrotasks();
    nextSetCatHandler = null;
    resolveStaleCatGet(raceTask);
    await flushMicrotasks();
    assert.equal(findNode(detailMount, (n) => n.id === "detail-category-select").value, "anime", "W-2: stale GET must NOT revert setTaskCategory");

    let resolveStaleAddTagGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveStaleAddTagGet = r; });
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    nextTaskGetHandler = null;
    const tagInpRace = findNode(detailMount, (n) => n.id === "detail-tag-input");
    tagInpRace.value = "4k";
    await tagInpRace.dispatch("input");
    nextAddTagsHandler = async () => Object.assign({}, raceTask, { category: "anime", tags: ["hd", "keep", "4k"] });
    await tagInpRace.dispatch("keydown", { key: "Enter", preventDefault() {} });
    await flushMicrotasks();
    nextAddTagsHandler = null;
    resolveStaleAddTagGet(raceTask);
    await flushMicrotasks();
    assert.ok(findNode(detailMount, (n) => n.getAttribute("data-tag-remove") === "4k"), "W-2: stale GET must NOT revert addTaskTags");

    let resolveStaleRmTagGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveStaleRmTagGet = r; });
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    nextTaskGetHandler = null;
    nextRemoveTagHandler = async () => Object.assign({}, raceTask, { category: "anime", tags: ["keep", "4k"] });
    await findNode(detailMount, (n) => n.getAttribute("data-tag-remove") === "hd").dispatch("click");
    await flushMicrotasks();
    nextRemoveTagHandler = null;
    resolveStaleRmTagGet(Object.assign({}, raceTask, { category: "anime", tags: ["hd", "keep", "4k"] }));
    await flushMicrotasks();
    assert.equal(findNode(detailMount, (n) => n.getAttribute("data-tag-remove") === "hd"), null, "W-2: stale GET must NOT revert removeTaskTag");
  }

  // === W-3: task:removed & 404 must invalidate in-flight GET and POST /location ===
  {
    const delTask = mkTask("00000000000000w3", { name: "DeletedTask", state: "paused", dir: "/downloads/del" });
    tasksById.set(delTask.id, delTask);
    detailMod.open(delTask.id);
    await flushMicrotasks();

    // Start both an in-flight GET and an in-flight POST /location.
    let resolveStaleGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveStaleGet = r; });
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(typeof resolveStaleGet, "function", "expected in-flight GET before task:removed");
    nextTaskGetHandler = null;

    let resolveStaleReloc;
    nextLocationHandler = () => new Promise((r) => { resolveStaleReloc = r; });
    const delDirInp = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
    delDirInp.value = "/mnt/ghost";
    await delDirInp.dispatch("input");
    const relocP = findNode(detailMount, (n) => n.classList.contains("detail-relocate-form")).dispatch("submit");
    await flushMicrotasks();
    assert.equal(typeof resolveStaleReloc, "function", "expected in-flight POST /location before task:removed");
    nextLocationHandler = null;

    // SSE delivers task:removed -> drawer enters notFound state.
    ctx.kakera.bus.emit("task:removed", { task_id: delTask.id });
    await flushMicrotasks();
    assert.ok(collectText(detailMount).includes("This task is no longer available."), "task:removed must render notFound state");
    assert.equal(findNode(detailMount, (n) => n.getAttribute("data-detail-relocate") === "true"), null, "notFound drawer must not render relocate card");

    // Stale pre-removal GET resolves -> must NOT resurrect task.
    resolveStaleGet(delTask);
    await flushMicrotasks();
    assert.ok(collectText(detailMount).includes("This task is no longer available."), "W-3: stale GET must NOT resurrect task:removed drawer");
    assert.equal(findNode(detailMount, (n) => n.getAttribute("data-detail-relocate") === "true"), null, "W-3: stale GET must NOT restore overview DOM");

    // Stale pre-removal POST /location resolves -> must NOT resurrect drawer or trigger another GET.
    const getsBeforeStaleLoc = taskGetCount;
    resolveStaleReloc(Object.assign({}, delTask, { dir: "/mnt/ghost" }));
    await relocP;
    await flushMicrotasks();
    assert.ok(collectText(detailMount).includes("This task is no longer available."), "W-3: stale POST /location must NOT resurrect task:removed drawer");
    assert.equal(taskGetCount, getsBeforeStaleLoc, "W-3: stale POST /location must NOT trigger loadTaskDetail after task:removed");

    // Repeat for 404 from loadTaskDetail while POST /location is in flight (rejecting or resolving).
    const delTask404 = mkTask("00000000000000w4", { name: "Task404", state: "paused", dir: "/downloads/404" });
    tasksById.set(delTask404.id, delTask404);
    detailMod.open(delTask404.id);
    await flushMicrotasks();

    let rejectStaleReloc404;
    nextLocationHandler = () => new Promise((_r, rej) => { rejectStaleReloc404 = rej; });
    const dirInp404 = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
    dirInp404.value = "/mnt/ghost404";
    await dirInp404.dispatch("input");
    const reloc404P = findNode(detailMount, (n) => n.classList.contains("detail-relocate-form")).dispatch("submit");
    await flushMicrotasks();
    nextLocationHandler = null;

    // Task disappears on server -> explicit Refresh gets 404.
    tasksById.delete(delTask404.id);
    await findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Refresh").dispatch("click");
    await flushMicrotasks();
    assert.ok(collectText(detailMount).includes("This task is no longer available."), "404 loadTaskDetail must render notFound state");

    rejectStaleReloc404(new Error("gone"));
    await reloc404P;
    await flushMicrotasks();
    assert.ok(collectText(detailMount).includes("This task is no longer available."), "W-3: stale POST /location rejection must NOT overwrite 404 drawer");
    assert.equal(findNode(detailMount, (n) => n.classList.contains("alert")), null, "W-3: stale POST /location rejection must NOT render alert on 404 drawer");
  }

  detailMod.close();
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

const drawerHardeningAndApiClient403NodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

function matchesSimpleSelector(el, sel) {
  const s = String(sel || "").trim();
  if (!s) return false;
  const attrMatch = s.match(/^\[([^=\]]+)="([^"]*)"\]$/);
  if (attrMatch) return el.getAttribute(attrMatch[1]) === attrMatch[2];
  if (s.startsWith("#")) return el.id === s.slice(1);
  if (s.startsWith(".")) return el.classList.contains(s.slice(1));
  return el.tagName === s.toUpperCase();
}

function makeFakeNode(tag) {
  const attrs = new Map();
  const classSet = new Set();
  const node = {
    tagName: String(tag || "DIV").toUpperCase(),
    nodeType: 1,
    _connectedRoot: false,
    id: "",
    type: "",
    name: "",
    value: "",
    checked: false,
    disabled: false,
    hidden: false,
    textContent: "",
    style: (() => {
      const props = new Map();
      return {
        setProperty(k, v) { props.set(String(k), String(v)); },
        getPropertyValue(k) { return props.has(String(k)) ? props.get(String(k)) : ""; },
        removeProperty(k) { const prev = props.get(String(k)) || ""; props.delete(String(k)); return prev; },
      };
    })(),
    children: [],
    parentNode: null,
    listeners: {},
    get isConnected() {
      let cur = node;
      while (cur) {
        if (cur._connectedRoot) return true;
        cur = cur.parentNode || null;
      }
      return false;
    },
    contains(other) {
      let cur = other;
      while (cur) {
        if (cur === node) return true;
        cur = cur.parentNode || null;
      }
      return false;
    },
    closest(selector) {
      const parts = String(selector || "").split(",").map((p) => p.trim()).filter(Boolean);
      let cur = node;
      while (cur) {
        for (const p of parts) {
          if (matchesSimpleSelector(cur, p)) return cur;
        }
        cur = cur.parentNode || null;
      }
      return null;
    },
    get innerHTML() { throw new Error("unexpected innerHTML read"); },
    set innerHTML(_v) { throw new Error("forbidden innerHTML write"); },
    get className() { return Array.from(classSet).join(" "); },
    set className(v) {
      classSet.clear();
      for (const tok of String(v || "").split(/\s+/)) if (tok) classSet.add(tok);
    },
    classList: {
      add(...xs) { for (const x of xs) if (x) classSet.add(x); },
      remove(...xs) { for (const x of xs) if (x) classSet.delete(x); },
      toggle(x, force) {
        if (force === undefined) {
          if (classSet.has(x)) { classSet.delete(x); return false; }
          classSet.add(x);
          return true;
        }
        if (force) classSet.add(x); else classSet.delete(x);
        return Boolean(force);
      },
      contains(x) { return classSet.has(x); },
    },
    setAttribute(k, v) {
      attrs.set(k, String(v));
      if (k === "id") node.id = String(v);
      if (k === "class") node.className = String(v);
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    appendChild(ch) {
      if (!ch) return ch;
      if (ch.nodeType === 11 && Array.isArray(ch.children)) {
        for (const sub of ch.children.slice()) node.appendChild(sub);
        return ch;
      }
      ch.parentNode = node;
      node.children.push(ch);
      return ch;
    },
    append(...items) { for (const it of items) node.appendChild(it); },
    removeChild(ch) {
      const idx = node.children.indexOf(ch);
      if (idx >= 0) {
        node.children.splice(idx, 1);
        ch.parentNode = null;
      }
      return ch;
    },
    replaceChildren(...items) {
      for (const ch of node.children) ch.parentNode = null;
      node.children = [];
      for (const it of items) node.appendChild(it);
    },
    addEventListener(ev, fn) {
      if (!node.listeners[ev]) node.listeners[ev] = [];
      node.listeners[ev].push(fn);
    },
    dispatch(ev, evtObj) {
      const list = (node.listeners[ev] || []).slice();
      const event = evtObj || { preventDefault() {}, stopPropagation() {}, target: node };
      const results = [];
      for (const fn of list) results.push(fn(event));
      return Promise.all(results);
    },
    querySelector(sel) {
      if (sel.startsWith("#")) return findNode(node, (n) => n.id === sel.slice(1));
      if (sel.startsWith(".")) return findNode(node, (n) => n.classList.contains(sel.slice(1)));
      return findNode(node, (n) => n.tagName === sel.toUpperCase());
    },
    querySelectorAll(sel) {
      if (sel.startsWith(".")) return findAllNodes(node, (n) => n.classList.contains(sel.slice(1)));
      return findAllNodes(node, (n) => n.tagName === sel.toUpperCase());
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

function findAllNodes(root, pred, out = []) {
  if (!root) return out;
  if (pred(root)) out.push(root);
  for (const ch of root.children || []) findAllNodes(ch, pred, out);
  return out;
}

function collectText(root) {
  if (!root) return "";
  let s = root.textContent ? String(root.textContent) : "";
  for (const ch of root.children || []) s += " " + collectText(ch);
  return s;
}

function formatTemplate(tpl, params) {
  let out = String(tpl || "");
  if (params && typeof params === "object") {
    for (const [k, v] of Object.entries(params)) {
      out = out.replaceAll("{" + k + "}", String(v));
    }
  }
  return out;
}

async function flushMicrotasks() {
  for (let i = 0; i < 8; i++) await Promise.resolve();
  await new Promise((r) => setTimeout(r, 15));
}

async function testEndToEndApiClient403ToDetail() {
  const detailMount = makeFakeNode("div");
  detailMount.id = "detail-drawer-mount";
  detailMount._connectedRoot = true;

  const registered = new Map();
  const toasts = [];
  const tasksById = new Map();
  let unauthCount = 0;
  let fetchRespOverride = null;

  const task403 = {
    id: "0000000000000403",
    name: "PermDeniedTask",
    protocol: "bt",
    state: "paused",
    dir: "/downloads/orig",
    files: [],
    progress: { total_length: 1000, completed_length: 500, uploaded_length: 0 },
    metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0 },
  };
  tasksById.set(task403.id, task403);

  const t = (key, params, fallback) => formatTemplate(fallback !== undefined ? fallback : key, params);

  const ctx = {
    console,
    TextEncoder,
    TextDecoder,
    URL,
    URLSearchParams,
    encodeURIComponent,
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    setTimeout,
    clearTimeout,
    setInterval: () => 1,
    clearInterval: () => {},
    fetch: async (url, init) => {
      if (fetchRespOverride) {
        const res = await fetchRespOverride(url, init);
        if (res) return res;
      }
      const method = String((init && init.method) || "GET").toUpperCase();
      if (method === "POST" && url === "/kakera/api/v1/tasks/" + task403.id + "/location") {
        return {
          status: 403,
          ok: false,
          text: async () => JSON.stringify({
            code: "permission_denied",
            message: "target directory is outside allowed roots",
          }),
        };
      }
      if (url === "/kakera/api/v1/tasks/" + task403.id + "/options") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ effective: {}, overrides: {} }) };
      }
      if (url === "/kakera/api/v1/tasks/" + task403.id) {
        return { status: 200, ok: true, text: async () => JSON.stringify(task403) };
      }
      return { status: 404, ok: false, text: async () => JSON.stringify({ code: "not_found", message: "not found" }) };
    },
    document: {
      hidden: false,
      activeElement: null,
      createElement: makeFakeNode,
      createDocumentFragment() {
        return {
          nodeType: 11,
          children: [],
          appendChild(c) { if (c) this.children.push(c); return c; },
          append(...items) { for (const it of items) this.appendChild(it); },
        };
      },
      getElementById(id) { return id === "detail-drawer-mount" ? detailMount : null; },
      addEventListener() {},
    },
  };
  ctx.globalThis = ctx;

  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "api-client.js"), "utf8"), ctx, { filename: "js/api-client.js" });
  const client = ctx.kakeraApiClient.create({
    getSecret: () => "secret-token",
    onUnauthorized: () => { unauthCount++; },
    translate: t,
  });

  ctx.kakera = {
    t,
    i18nKey: (k) => k,
    renderMessage(desc) {
      if (!desc) return "";
      if (typeof desc === "string") return desc;
      const params = desc.params ? Object.assign({}, desc.params) : {};
      if (desc.err && params.message === undefined) params.message = String(desc.err.message || "");
      return t(desc.key || "", params, desc.fallback !== undefined ? desc.fallback : desc.key);
    },
    formatBytes: (n) => String(n) + " B",
    formatSpeed: (n) => String(n) + " B/s",
    formatETA: () => "--",
    formatTimestamp: (v) => String(v || "--"),
    formatProtocol: (p) => String(p || "bt"),
    normalizeProtocol: (p) => String(p || "bt"),
    formatState: (s) => String(s || "paused"),
    formatErrorKind: (k) => String(k || ""),
    formatErrorDetail: (e) => String(e && e.message ? e.message : e || ""),
    deriveTaskName: (tk) => tk.name || tk.id,
    showToast(key, params, kind, fallback) { toasts.push({ key, kind, msg: t(key, params, fallback) }); },
    showError(key, params, err, fallback) {
      const merged = Object.assign({ message: String(err && err.message ? err.message : err || "") }, params || {});
      toasts.push({ key, kind: "err", msg: t(key, merged, fallback) });
    },
    refreshAll: () => Promise.resolve(true),
    register(name, mod) { registered.set(name, mod); },
    state: { tasksById, capabilities: { apiV1: true, hasBT: true } },
    bus: { on() { return () => {}; } },
    apiFetch: client.apiFetch,
  };

  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "detail.js"), "utf8"), ctx, { filename: "js/detail.js" });
  const detailMod = registered.get("detail");
  assert.ok(detailMod, "detail module must register");
  detailMod.mount();

  detailMod.open(task403.id);
  await flushMicrotasks();

  // Verify initial W-8 a11y attributes before error.
  const descEl = findNode(detailMount, (n) => n.id === "detail-relocate-desc");
  assert.ok(descEl, "W-8: relocate description element must have id detail-relocate-desc");
  const moveHintEl = findNode(detailMount, (n) => n.id === "detail-relocate-move-files-hint");
  assert.ok(moveHintEl, "W-8: move files hint must have id detail-relocate-move-files-hint");
  const resumeHintEl = findNode(detailMount, (n) => n.id === "detail-relocate-auto-resume-hint");
  assert.ok(resumeHintEl, "W-8: auto resume hint must have id detail-relocate-auto-resume-hint");

  const initDirInp = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
  const initMoveCb = findNode(detailMount, (n) => n.id === "detail-relocate-move-files");
  const initResumeCb = findNode(detailMount, (n) => n.id === "detail-relocate-auto-resume");
  assert.equal(initDirInp.getAttribute("aria-invalid"), "false", "W-8: dirInput starts aria-invalid=false");
  assert.equal(initDirInp.getAttribute("aria-describedby"), "detail-relocate-desc", "W-8: dirInput aria-describedby links desc");
  assert.equal(initMoveCb.getAttribute("aria-describedby"), "detail-relocate-move-files-hint", "W-8: moveCb aria-describedby links hint");
  assert.equal(initResumeCb.getAttribute("aria-describedby"), "detail-relocate-auto-resume-hint", "W-8: resumeCb aria-describedby links hint");

  // Submit relocate -> real api-client.js receives HTTP 403 permission_denied.
  initDirInp.value = "/etc/forbidden";
  await initDirInp.dispatch("input");
  await findNode(detailMount, (n) => n.classList.contains("detail-relocate-form")).dispatch("submit");
  await flushMicrotasks();

  assert.equal(unauthCount, 0, "W-9: HTTP 403 permission_denied must NOT invoke api-client onUnauthorized");
  const errBox = findNode(detailMount, (n) => n.id === "detail-relocate-error" && n.getAttribute("role") === "alert");
  assert.ok(errBox, "W-9/W-8: inline role=alert error box #detail-relocate-error must render on 403");
  assert.ok(
    collectText(errBox).includes("target directory is outside allowed roots"),
    "W-9: inline alert must display 403 permission_denied message, got: " + collectText(errBox)
  );
  assert.ok(
    toasts.some((x) => x.key === "toast.relocateFailed" && x.msg.includes("target directory is outside allowed roots")),
    "W-9: error toast must display 403 permission_denied message"
  );

  // W-8: dirInput reflects aria-invalid="true" and aria-describedby includes error box ID, then clears on edit.
  const errDirInp = findNode(detailMount, (n) => n.id === "detail-relocate-dir");
  assert.equal(errDirInp.value, "/etc/forbidden", "failed 403 relocate must preserve draft dir");
  assert.equal(errDirInp.getAttribute("aria-invalid"), "true", "W-8: dirInput must set aria-invalid=true when error shown");
  assert.equal(
    errDirInp.getAttribute("aria-describedby"),
    "detail-relocate-desc detail-relocate-error",
    "W-8: dirInput aria-describedby must include detail-relocate-error when error shown"
  );
  errDirInp.value = "/downloads/allowed";
  await errDirInp.dispatch("input");
  assert.equal(findNode(detailMount, (n) => n.id === "detail-relocate-error"), null, "W-8: editing dirInput clears error box");
  assert.equal(errDirInp.getAttribute("aria-invalid"), "false", "W-8: editing dirInput resets aria-invalid=false");
  assert.equal(errDirInp.getAttribute("aria-describedby"), "detail-relocate-desc", "W-8: editing dirInput removes error id from aria-describedby");

  // Sanity-check that HTTP 401 on the same api-client instance DOES trigger onUnauthorized.
  fetchRespOverride = async () => ({
    status: 401,
    ok: false,
    text: async () => JSON.stringify({ code: "unauthorized", message: "bad secret" }),
  });
  await assert.rejects(() => client.getVersion(), (err) => err && err.status === 401 && err.isAuth === true);
  assert.equal(unauthCount, 1, "HTTP 401 must invoke onUnauthorized");

  detailMod.close();
}

async function testW5W6W7W8Regressions() {
  // W-8: Verify CSS specificity fix and margin cleanup rules in detail.css.
  const detailCSS = fs.readFileSync(path.join(assetsDir, "css", "detail.css"), "utf8");
  assert.match(
    detailCSS,
    /\.detail-relocate-form\s+input\.table-mono\s*\{[^}]*font-family\s*:\s*var\(--font-mono\)/,
    "W-8: detail.css must set font-family: var(--font-mono) on .detail-relocate-form input.table-mono"
  );
  assert.match(
    detailCSS,
    /\.detail-relocate-card\s*>\s*p\.field-hint\s*\{[^}]*margin\s*:\s*0/,
    "W-8: detail.css must zero margin on .detail-relocate-card > p.field-hint"
  );
  assert.match(
    detailCSS,
    /\.detail-relocate-card\s+\.alert\s*\{[^}]*margin-block-end\s*:\s*0/,
    "W-8: detail.css must zero margin-block-end on .detail-relocate-card .alert"
  );

  const detailMount = makeFakeNode("div");
  detailMount.id = "detail-drawer-mount";
  detailMount._connectedRoot = true;
  const tasksMount = makeFakeNode("div");
  tasksMount.id = "tasks-mount";
  tasksMount._connectedRoot = true;
  const outsideInput = makeFakeNode("input");
  outsideInput.id = "outside-search";
  outsideInput._connectedRoot = true;

  let activeElement = null;
  const intervals = new Map();
  let nextIntervalId = 1;
  const registered = new Map();
  const busListeners = new Map();
  const toasts = [];
  const tasksById = new Map();
  const optionsById = new Map();
  let taskGetCount = 0;

  let nextTaskGetHandler = null;
  let nextConfirmHandler = null;
  let nextDeleteHandler = null;
  let nextPauseHandler = null;
  let nextSetCatHandler = null;
  let nextAddTagsHandler = null;
  let nextRemoveTagHandler = null;
  let nextFilesPatchHandler = null;

  const t = (key, params, fallback) => formatTemplate(fallback !== undefined ? fallback : key, params);

  const ctx = {
    console,
    TextEncoder,
    TextDecoder,
    URL,
    URLSearchParams,
    encodeURIComponent,
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    setTimeout,
    clearTimeout,
    setInterval(fn) {
      const id = nextIntervalId++;
      intervals.set(id, fn);
      return id;
    },
    clearInterval(id) { intervals.delete(id); },
    document: {
      hidden: false,
      get activeElement() { return activeElement; },
      createElement: makeFakeNode,
      createDocumentFragment() {
        return {
          nodeType: 11,
          children: [],
          appendChild(c) { if (c) this.children.push(c); return c; },
          append(...items) { for (const it of items) this.appendChild(it); },
        };
      },
      getElementById(id) {
        if (id === "detail-drawer-mount") return detailMount;
        if (id === "tasks-mount") return tasksMount;
        return null;
      },
      addEventListener() {},
    },
  };
  ctx.globalThis = ctx;

  ctx.kakera = {
    t,
    i18nKey: (k) => k,
    renderMessage(desc) {
      if (!desc) return "";
      if (typeof desc === "string") return desc;
      return t(desc.key || "", desc.params || null, desc.fallback !== undefined ? desc.fallback : desc.key);
    },
    formatBytes: (n) => String(n) + " B",
    formatSpeed: (n) => String(n) + " B/s",
    formatETA: () => "--",
    formatTimestamp: (v) => String(v || "--"),
    formatProtocol: (p) => String(p || "bt"),
    normalizeProtocol: (p) => String(p || "bt"),
    formatState: (s) => String(s || "active"),
    formatErrorKind: (k) => String(k || ""),
    formatErrorDetail: (e) => String(e && e.message ? e.message : e || ""),
    deriveTaskName: (tk) => tk.name || tk.id,
    confirm: async (opts) => {
      if (nextConfirmHandler) return nextConfirmHandler(opts);
      return { confirmed: true, deleteFiles: false };
    },
    toast(msg, kind) { toasts.push({ msg: String(msg), kind }); },
    showToast(key, params, kind, fallback) { toasts.push({ key, kind, msg: t(key, params, fallback) }); },
    showError(key, params, err, fallback) {
      const merged = Object.assign({ message: String(err && err.message ? err.message : err || "") }, params || {});
      toasts.push({ key, kind: "err", msg: t(key, merged, fallback) });
    },
    refreshAll: () => Promise.resolve(true),
    register(name, mod) { registered.set(name, mod); },
    state: {
      tasks: [],
      tasksTotal: 0,
      tasksById,
      capabilities: { apiV1: true, hasCategories: true, hasTags: true, hasBT: true, hasTrackers: true },
    },
    bus: {
      on(ev, fn) {
        if (!busListeners.has(ev)) busListeners.set(ev, []);
        busListeners.get(ev).push(fn);
        return () => {};
      },
      emit(ev, payload) {
        for (const fn of busListeners.get(ev) || []) fn(payload);
      },
    },
    taxonomy: {
      isAvailable: () => true,
      hasCategories: () => true,
      hasTags: () => true,
      getCategories: () => [{ name: "movies" }, { name: "anime" }, { name: "docs" }],
      getTags: () => [{ name: "hd" }, { name: "4k" }, { name: "keep" }, { name: "tag1" }, { name: "tag2" }],
      parseTagInput: (raw) => ({ ok: true, tags: String(raw || "").split(",").map((s) => s.trim()).filter(Boolean) }),
      formatValidationError: () => "invalid tag",
      createCategoryBadge() { return makeFakeNode("span"); },
      createTagChip(name, opts) {
        const chip = makeFakeNode("span");
        chip.className = "chip";
        chip.setAttribute("data-tag-chip", name);
        chip.appendChild(Object.assign(makeFakeNode("span"), { textContent: name }));
        if (opts && typeof opts.onRemove === "function") {
          const rm = makeFakeNode("button");
          rm.type = "button";
          rm.setAttribute("data-tag-remove", name);
          rm.addEventListener("click", () => opts.onRemove());
          chip.appendChild(rm);
        }
        if (opts && typeof opts.onClick === "function") {
          const btn = makeFakeNode("button");
          btn.type = "button";
          btn.setAttribute("data-tag-suggest", name);
          btn.addEventListener("click", () => opts.onClick());
          chip.appendChild(btn);
        }
        return chip;
      },
      async setTaskCategory(id, cat) {
        if (nextSetCatHandler) return nextSetCatHandler(id, cat);
        return Object.assign({}, tasksById.get(id), { category: cat || "" });
      },
      async removeTaskTag(id, tg) {
        if (nextRemoveTagHandler) return nextRemoveTagHandler(id, tg);
        const cur = tasksById.get(id);
        return Object.assign({}, cur, { tags: (cur.tags || []).filter((x) => x !== tg) });
      },
      async addTaskTags(id, tags) {
        if (nextAddTagsHandler) return nextAddTagsHandler(id, tags);
        const cur = tasksById.get(id);
        return Object.assign({}, cur, { tags: (cur.tags || []).concat(tags) });
      },
    },
    apiFetch: async (url, init) => {
      const method = String((init && init.method) || "GET").toUpperCase();
      if (method === "PATCH" && url.endsWith("/files")) {
        if (nextFilesPatchHandler) return nextFilesPatchHandler(url, init);
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/files".length));
        return tasksById.get(id);
      }
      if (method === "DELETE" && url.startsWith("/kakera/api/v1/tasks/")) {
        if (nextDeleteHandler) return nextDeleteHandler(url, init);
        return { status: "ok" };
      }
      if (method === "POST" && url.endsWith("/pause")) {
        if (nextPauseHandler) return nextPauseHandler(url, init);
        return { status: "ok" };
      }
      if (url.endsWith("/options")) {
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/options".length));
        return optionsById.get(id) || { effective: { split: 4 }, overrides: {} };
      }
      if (url.startsWith("/kakera/api/v1/tasks/")) {
        taskGetCount++;
        const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length));
        if (nextTaskGetHandler) return nextTaskGetHandler(id, url, init);
        const tk = tasksById.get(id);
        if (!tk) throw Object.assign(new Error("not found"), { status: 404 });
        return tk;
      }
      return {};
    },
  };

  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "config-validators.js"), "utf8"), ctx, { filename: "js/config-validators.js" });
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "task-options.js"), "utf8"), ctx, { filename: "js/task-options.js" });
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "detail.js"), "utf8"), ctx, { filename: "js/detail.js" });
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "tasks.js"), "utf8"), ctx, { filename: "js/tasks.js" });

  const detailMod = registered.get("detail");
  const tasksMod = registered.get("tasks");
  detailMod.mount();
  tasksMod.mount();

  function mkTask(id, overrides) {
    return Object.assign({
      id,
      name: "task-" + id,
      protocol: "bt",
      state: "active",
      dir: "/downloads",
      category: "movies",
      tags: ["hd", "keep"],
      uris: ["https://example.com/" + id + ".bin"],
      files: [
        { index: 0, path: "a.bin", length: 1000, completed_length: 500, selected: true, priority: 0 },
        { index: 1, path: "b.bin", length: 1000, completed_length: 500, selected: true, priority: 0 },
      ],
      progress: { total_length: 2000, completed_length: 1000, uploaded_length: 0 },
      metrics: { download_speed: 100, upload_speed: 0, connections: 2, num_seeders: 1, verified_length: 0 },
    }, overrides || {});
  }

  // === W-5a: addTaskTags preserves mid-flight tagInput edits & clears only matching input ===
  {
    const tk = mkTask("0000000000000w5a");
    tasksById.set(tk.id, tk);
    detailMod.open(tk.id);
    await flushMicrotasks();

    let resolveAdd1;
    nextAddTagsHandler = () => new Promise((r) => { resolveAdd1 = r; });
    const inp = findNode(detailMount, (n) => n.id === "detail-tag-input");
    inp.value = "tag1";
    await inp.dispatch("input");
    const addP1 = inp.dispatch("keydown", { key: "Enter", preventDefault() {} });
    await flushMicrotasks();

    // User types something new while addTaskTags("tag1") is still in flight.
    inp.value = "tag2-in-progress";
    await inp.dispatch("input");
    resolveAdd1(Object.assign({}, tk, { tags: ["hd", "keep", "tag1"] }));
    await addP1;
    await flushMicrotasks();
    nextAddTagsHandler = null;

    assert.equal(
      findNode(detailMount, (n) => n.id === "detail-tag-input").value,
      "tag2-in-progress",
      "W-5: mid-flight typed tagInput must be preserved when earlier addTaskTags resolves"
    );
    assert.ok(
      findNode(detailMount, (n) => n.getAttribute("data-tag-chip") === "tag1"),
      "W-5: newly added tag1 chip must render"
    );

    // Clicking a suggestion chip must not wipe unrelated tagInput draft.
    nextAddTagsHandler = async (_id, tags) => Object.assign({}, tk, { tags: ["hd", "keep", "tag1"].concat(tags) });
    const sug4k = findNode(detailMount, (n) => n.getAttribute("data-tag-suggest") === "4k");
    assert.ok(sug4k, "expected 4k suggestion chip");
    await sug4k.dispatch("click");
    await flushMicrotasks();
    assert.equal(
      findNode(detailMount, (n) => n.id === "detail-tag-input").value,
      "tag2-in-progress",
      "W-5: clicking suggestion chip must preserve unrelated tagInput draft"
    );

    // Submitting exact matching input without further typing clears tagInput on resolve.
    const inp2 = findNode(detailMount, (n) => n.id === "detail-tag-input");
    nextAddTagsHandler = async (_id, tags) => Object.assign({}, tk, { tags: ["hd", "keep", "tag1", "4k"].concat(tags) });
    await inp2.dispatch("keydown", { key: "Enter", preventDefault() {} });
    await flushMicrotasks();
    nextAddTagsHandler = null;
    assert.equal(
      findNode(detailMount, (n) => n.id === "detail-tag-input").value,
      "",
      "W-5: matching submitted tagInput must clear after successful addTaskTags"
    );
  }

  // === W-5b: runDetailAction double-click guard (single confirm, finally cleanup, epoch isolation) ===
  {
    const tkA = mkTask("0000000000000w5b");
    const tkB = mkTask("000000000000w5b2", { name: "TaskB" });
    tasksById.set(tkA.id, tkA);
    tasksById.set(tkB.id, tkB);
    detailMod.open(tkA.id);
    await flushMicrotasks();

    let confirmCount = 0;
    let resolveConfirm1;
    nextConfirmHandler = () => {
      confirmCount++;
      return new Promise((r) => { resolveConfirm1 = r; });
    };

    const removeBtn = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Remove");
    const purgeBtn = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Purge");
    assert.ok(removeBtn && purgeBtn, "expected Remove and Purge action buttons");

    const p1 = removeBtn.dispatch("click");
    const p2 = removeBtn.dispatch("click");
    const p3 = purgeBtn.dispatch("click");
    await flushMicrotasks();
    assert.equal(confirmCount, 1, "W-5: double-clicking Remove/Purge must invoke kakera.confirm only once");
    assert.equal(removeBtn.disabled, true, "W-5: action buttons must disable while actionBusy");
    assert.equal(purgeBtn.disabled, true, "W-5: sibling action buttons must disable while actionBusy");

    // Cancel confirm -> actionBusy clears in finally and buttons re-enable.
    resolveConfirm1({ confirmed: false, deleteFiles: false });
    await Promise.all([p1, p2, p3]);
    await flushMicrotasks();
    assert.equal(removeBtn.disabled, false, "W-5: action buttons must re-enable after cancelled confirm");

    // Confirm Purge -> double-click while DELETE is in flight triggers only 1 DELETE.
    let deleteCount = 0;
    let resolveDeleteA;
    nextConfirmHandler = async () => {
      confirmCount++;
      return { confirmed: true, deleteFiles: false };
    };
    nextDeleteHandler = () => {
      deleteCount++;
      return new Promise((r) => { resolveDeleteA = r; });
    };

    const purgeP1 = purgeBtn.dispatch("click");
    await flushMicrotasks();
    const purgeP2 = purgeBtn.dispatch("click");
    await flushMicrotasks();
    assert.equal(confirmCount, 2, "W-5: second click during in-flight DELETE must not reopen confirm");
    assert.equal(deleteCount, 1, "W-5: second click during in-flight DELETE must not send duplicate DELETE");

    // Switch to Task B while Task A's DELETE is still in flight -> Task B actionBusy must start false,
    // and Task A's finally must NOT clear Task B's active actionBusy.
    detailMod.open(tkB.id);
    await flushMicrotasks();
    const pauseBtnB = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Pause");
    assert.equal(pauseBtnB.disabled, false, "W-5: switching drawer must reset actionBusy for Task B");
    let pauseCountB = 0;
    let resolvePauseB;
    nextPauseHandler = () => {
      pauseCountB++;
      return new Promise((r) => { resolvePauseB = r; });
    };
    const pausePB = pauseBtnB.dispatch("click");
    await flushMicrotasks();
    assert.equal(pauseBtnB.disabled, true, "W-5: Task B actionBusy active while Pause in flight");

    // Resolve stale Task A DELETE now.
    resolveDeleteA({ status: "ok" });
    await Promise.all([purgeP1, purgeP2]);
    await flushMicrotasks();
    assert.equal(pauseBtnB.disabled, true, "W-5: stale Task A finally must NOT clear Task B actionBusy");
    await pauseBtnB.dispatch("click");
    assert.equal(pauseCountB, 1, "W-5: Task B duplicate Pause must still be blocked");

    resolvePauseB({ status: "ok" });
    await pausePB;
    await flushMicrotasks();
    nextConfirmHandler = null;
    nextDeleteHandler = null;
    nextPauseHandler = null;
  }

  // === W-5c/d/e: Out-of-order setTaskCategory, tags, file priority & detached closure rollback ===
  {
    const tk = mkTask("0000000000000w5c", { category: "movies", tags: ["hd", "keep"] });
    tasksById.set(tk.id, tk);
    detailMod.open(tk.id);
    await flushMicrotasks();

    // Out-of-order setTaskCategory: req 1 ("anime") then req 2 ("docs"); req 2 resolves first.
    const catResolvers = [];
    nextSetCatHandler = (_id, cat) => new Promise((resolve, reject) => { catResolvers.push({ cat, resolve, reject }); });
    const catSel = findNode(detailMount, (n) => n.id === "detail-category-select");
    catSel.value = "anime";
    const catP1 = catSel.dispatch("change");
    catSel.value = "docs";
    const catP2 = catSel.dispatch("change");
    await flushMicrotasks();
    assert.equal(catResolvers.length, 2);

    catResolvers[1].resolve(Object.assign({}, tk, { category: "docs" }));
    await catP2;
    await flushMicrotasks();
    assert.equal(findNode(detailMount, (n) => n.id === "detail-category-select").value, "docs");

    // Stale req 1 resolves later -> must NOT overwrite "docs".
    catResolvers[0].resolve(Object.assign({}, tk, { category: "anime" }));
    await catP1;
    await flushMicrotasks();
    assert.equal(
      findNode(detailMount, (n) => n.id === "detail-category-select").value,
      "docs",
      "W-5: stale out-of-order setTaskCategory must not clobber newer category"
    );

    // Stale category rejection while newer request is in flight must NOT rollback newer state.
    catResolvers.length = 0;
    const catSel2 = findNode(detailMount, (n) => n.id === "detail-category-select");
    catSel2.value = "anime";
    const catFailP = catSel2.dispatch("change");
    catSel2.value = "movies";
    const catOkP = catSel2.dispatch("change");
    await flushMicrotasks();
    catResolvers[0].reject(new Error("stale cat error"));
    await catFailP;
    await flushMicrotasks();
    catResolvers[1].resolve(Object.assign({}, tk, { category: "movies" }));
    await catOkP;
    await flushMicrotasks();
    assert.equal(
      findNode(detailMount, (n) => n.id === "detail-category-select").value,
      "movies",
      "W-5: stale setTaskCategory rejection must not clobber newer category"
    );

    // In-place DOM preservation across taxonomy:changed + error rollback for setTaskCategory.
    let rejectInPlaceCat;
    nextSetCatHandler = () => new Promise((_r, rej) => { rejectInPlaceCat = rej; });
    const origCatSel = findNode(detailMount, (n) => n.id === "detail-category-select");
    origCatSel.value = "anime";
    const inPlaceCatP = origCatSel.dispatch("change");
    await flushMicrotasks();
    // taxonomy:changed patches Overview in-place without detaching #detail-category-select.
    ctx.kakera.bus.emit("taxonomy:changed", {});
    await flushMicrotasks();
    assert.equal(origCatSel.isConnected, true, "in-place patch: origCatSel should stay connected across taxonomy:changed");
    assert.equal(
      findNode(detailMount, (n) => n.id === "detail-category-select"),
      origCatSel,
      "in-place patch: taxonomy:changed must reuse the same #detail-category-select DOM node"
    );
    origCatSel.value = "anime";
    rejectInPlaceCat(new Error("server error"));
    await inPlaceCatP;
    await flushMicrotasks();
    assert.equal(
      findNode(detailMount, (n) => n.id === "detail-category-select").value,
      "movies",
      "W-5: category error rollback must restore value from dState.task in-place"
    );

    // Detached closure rollback for setTaskCategory after a genuine locale rebuild.
    let rejectDetachedCat;
    nextSetCatHandler = () => new Promise((_r, rej) => { rejectDetachedCat = rej; });
    const origCatSelLocale = findNode(detailMount, (n) => n.id === "detail-category-select");
    origCatSelLocale.value = "anime";
    const detachedCatP = origCatSelLocale.dispatch("change");
    await flushMicrotasks();
    detailMod.onLocaleChange();
    await flushMicrotasks();
    assert.equal(origCatSelLocale.isConnected, false, "setup: origCatSelLocale should be detached after genuine locale rebuild");
    const liveCatSelBeforeReject = findNode(detailMount, (n) => n.id === "detail-category-select");
    assert.notEqual(liveCatSelBeforeReject, origCatSelLocale, "setup: locale rebuild must mount a fresh #detail-category-select");
    liveCatSelBeforeReject.value = "anime";
    rejectDetachedCat(new Error("server error after locale rebuild"));
    await detachedCatP;
    await flushMicrotasks();
    nextSetCatHandler = null;
    assert.equal(
      findNode(detailMount, (n) => n.id === "detail-category-select").value,
      "movies",
      "W-5: category error rollback must re-render from dState.task instead of mutating detached closure element"
    );

    // Out-of-order removeTaskTag: remove "hd" (req 1) & "keep" (req 2); req 2 resolves first with [].
    const rmResolvers = [];
    nextRemoveTagHandler = (_id, tg) => new Promise((resolve) => { rmResolvers.push({ tg, resolve }); });
    const rmHdP = findNode(detailMount, (n) => n.getAttribute("data-tag-remove") === "hd").dispatch("click");
    const rmKeepP = findNode(detailMount, (n) => n.getAttribute("data-tag-remove") === "keep").dispatch("click");
    await flushMicrotasks();
    rmResolvers[1].resolve(Object.assign({}, tk, { category: "movies", tags: [] }));
    await rmKeepP;
    await flushMicrotasks();
    rmResolvers[0].resolve(Object.assign({}, tk, { category: "movies", tags: ["keep"] }));
    await rmHdP;
    await flushMicrotasks();
    nextRemoveTagHandler = null;
    assert.equal(
      findNode(detailMount, (n) => n.getAttribute("data-tag-remove") === "keep"),
      null,
      "W-5: stale out-of-order removeTaskTag must not resurrect removed tag"
    );

    // Out-of-order file priority pSel + multi-file concurrency + detached closure rollback.
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
    await flushMicrotasks();

    const prioReqs = [];
    nextFilesPatchHandler = (_url, init) => new Promise((resolve, reject) => { prioReqs.push({ body: init.body, resolve, reject }); });
    const getPrioSelects = () => findAllNodes(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "SELECT");

    let pSels = getPrioSelects();
    pSels[0].value = "2";
    const prP1 = pSels[0].dispatch("change");
    pSels[0].value = "-1";
    const prP2 = pSels[0].dispatch("change");
    await flushMicrotasks();
    assert.equal(prioReqs.length, 2);

    // Req 2 resolves first (-1), then req 1 resolves second (2).
    prioReqs[1].resolve(Object.assign({}, tk, {
      files: [
        { index: 0, path: "a.bin", length: 1000, completed_length: 500, selected: true, priority: -1 },
        { index: 1, path: "b.bin", length: 1000, completed_length: 500, selected: true, priority: 0 },
      ],
    }));
    await prP2;
    await flushMicrotasks();
    prioReqs[0].resolve(Object.assign({}, tk, {
      files: [
        { index: 0, path: "a.bin", length: 1000, completed_length: 500, selected: true, priority: 2 },
        { index: 1, path: "b.bin", length: 1000, completed_length: 500, selected: true, priority: 0 },
      ],
    }));
    await prP1;
    await flushMicrotasks();
    assert.equal(getPrioSelects()[0].value, "-1", "W-5: stale out-of-order file priority must not clobber newer priority");

    // Multi-file concurrent priority updates: file 0 -> 2, file 1 -> 1; file 1 resolves first, file 0 second.
    prioReqs.length = 0;
    pSels = getPrioSelects();
    pSels[0].value = "2";
    const mfP0 = pSels[0].dispatch("change");
    pSels[1].value = "1";
    const mfP1 = pSels[1].dispatch("change");
    await flushMicrotasks();
    prioReqs[1].resolve(Object.assign({}, tk, {
      files: [
        { index: 0, path: "a.bin", length: 1000, completed_length: 500, selected: true, priority: -1 },
        { index: 1, path: "b.bin", length: 1000, completed_length: 500, selected: true, priority: 1 },
      ],
    }));
    await mfP1;
    await flushMicrotasks();
    prioReqs[0].resolve(Object.assign({}, tk, {
      files: [
        { index: 0, path: "a.bin", length: 1000, completed_length: 500, selected: true, priority: 2 },
        { index: 1, path: "b.bin", length: 1000, completed_length: 500, selected: true, priority: 0 },
      ],
    }));
    await mfP0;
    await flushMicrotasks();
    assert.deepEqual(
      getPrioSelects().map((s) => s.value),
      ["2", "1"],
      "W-5: concurrent priority updates on different files must preserve both files' latest priorities"
    );

    // In-place DOM preservation across silent polling + error rollback for file priority pSel.
    prioReqs.length = 0;
    const origPSel = getPrioSelects()[0];
    origPSel.value = "-1";
    const inPlacePrP = origPSel.dispatch("change");
    await flushMicrotasks();
    // Trigger silent GET polling while unfocused: mount-once Files tab keeps origPSel connected.
    const latestFilesTask = Object.assign({}, tk, {
      files: [
        { index: 0, path: "a.bin", length: 1000, completed_length: 500, selected: true, priority: 2 },
        { index: 1, path: "b.bin", length: 1000, completed_length: 500, selected: true, priority: 1 },
      ],
    });
    tasksById.set(tk.id, latestFilesTask);
    activeElement = null;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(origPSel.isConnected, true, "in-place patch: origPSel should stay connected across silent polling");
    assert.equal(getPrioSelects()[0], origPSel, "in-place patch: silent polling must reuse the same file priority select");
    origPSel.value = "-1";
    prioReqs[0].reject(new Error("priority patch failed"));
    await inPlacePrP;
    await flushMicrotasks();
    assert.equal(
      getPrioSelects()[0].value,
      "2",
      "W-5: priority error rollback must restore value from dState.task in-place"
    );

    // Detached closure rollback for file priority pSel after a genuine tab switch rebuild.
    prioReqs.length = 0;
    const origPSelTab = getPrioSelects()[0];
    origPSelTab.value = "-1";
    const detachPrP = origPSelTab.dispatch("change");
    await flushMicrotasks();
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "overview").dispatch("click");
    await flushMicrotasks();
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
    await flushMicrotasks();
    assert.equal(origPSelTab.isConnected, false, "setup: origPSelTab should be detached after genuine tab rebuild");
    const livePSelBeforeReject = getPrioSelects()[0];
    assert.notEqual(livePSelBeforeReject, origPSelTab, "setup: tab switch must mount a fresh file priority select");
    livePSelBeforeReject.value = "-1";
    prioReqs[0].reject(new Error("priority patch failed after tab rebuild"));
    await detachPrP;
    await flushMicrotasks();
    nextFilesPatchHandler = null;
    assert.equal(
      getPrioSelects()[0].value,
      "2",
      "W-5: priority error rollback must re-render from dState.task instead of mutating detached closure element"
    );
  }

  // === W-6: Generalized drawer-wide interactive focus preservation across options, files, uris tabs ===
  {
    const tk = mkTask("00000000000000w6", { name: "FocusAllTabs", state: "active" });
    tasksById.set(tk.id, tk);
    optionsById.set(tk.id, { effective: { split: 4 }, overrides: {} });
    detailMod.open(tk.id);
    await flushMicrotasks();

    // W-6a: Options tab (optionsDraft.size === 0) preserves focus on input/textarea/select during polling & in-flight GET.
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "options").dispatch("click");
    await flushMicrotasks();
    let resolveOptGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveOptGet = r; });
    activeElement = null;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(typeof resolveOptGet, "function", "expected timer to start GET on options tab");
    nextTaskGetHandler = null;

    const optSplitInp = findNode(detailMount, (n) => n.id === "detail-opt-split");
    assert.ok(optSplitInp && optSplitInp.isConnected, "expected #detail-opt-split input");
    activeElement = optSplitInp;

    // In-flight GET resolves while user focused #detail-opt-split (without modifying value yet!).
    resolveOptGet(Object.assign({}, tk, { name: "FocusAllTabs-OptUpdated" }));
    await flushMicrotasks();
    assert.equal(optSplitInp.isConnected, true, "W-6: in-flight GET must NOT detach focused options input");

    // Next timer tick while focused must pause polling.
    const getsBeforeOptTick = taskGetCount;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(taskGetCount, getsBeforeOptTick, "W-6: polling must pause while options input is focused even when clean");

    // Blur -> next timer tick flushes deferred render cleanly!
    activeElement = null;
    tasksById.set(tk.id, Object.assign({}, tk, { name: "FocusAllTabs-OptUpdated" }));
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.ok(collectText(detailMount).includes("FocusAllTabs-OptUpdated"), "W-6: deferred options update must flush when focus leaves");

    // W-6b: Files tab (filesDirty === false) preserves focus on file priority <select> and checkbox.
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
    await flushMicrotasks();
    let resolveFilesGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveFilesGet = r; });
    activeElement = null;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    nextTaskGetHandler = null;

    const filePrioSel = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "SELECT");
    assert.ok(filePrioSel && filePrioSel.isConnected, "expected file priority select");
    activeElement = filePrioSel;
    resolveFilesGet(Object.assign({}, tk, { name: "FocusAllTabs-FilesUpdated" }));
    await flushMicrotasks();
    assert.equal(filePrioSel.isConnected, true, "W-6: in-flight GET must NOT detach focused file priority select");

    const getsBeforeFilesTick = taskGetCount;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(taskGetCount, getsBeforeFilesTick, "W-6: polling must pause while file priority select is focused");

    const fileCb = findNode(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.type === "checkbox");
    activeElement = fileCb;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(taskGetCount, getsBeforeFilesTick, "W-6: polling must pause while file checkbox is focused");

    activeElement = null;
    tasksById.set(tk.id, Object.assign({}, tk, { name: "FocusAllTabs-FilesUpdated" }));
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.ok(collectText(detailMount).includes("FocusAllTabs-FilesUpdated"), "W-6: deferred files update must flush when focus leaves");

    // W-6c: URIs tab (hotswapUris === "") preserves focus on #detail-hotswap-uris and flushes on focusout outside drawer.
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "uris").dispatch("click");
    await flushMicrotasks();
    let resolveUrisGet;
    nextTaskGetHandler = () => new Promise((r) => { resolveUrisGet = r; });
    activeElement = null;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    nextTaskGetHandler = null;

    const hsUrisTa = findNode(detailMount, (n) => n.id === "detail-hotswap-uris");
    assert.ok(hsUrisTa && hsUrisTa.isConnected, "expected #detail-hotswap-uris textarea");
    activeElement = hsUrisTa;
    resolveUrisGet(Object.assign({}, tk, { name: "FocusAllTabs-UrisUpdated" }));
    await flushMicrotasks();
    assert.equal(hsUrisTa.isConnected, true, "W-6: in-flight GET must NOT detach focused #detail-hotswap-uris before first keystroke");

    const getsBeforeUrisTick = taskGetCount;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.equal(taskGetCount, getsBeforeUrisTick, "W-6: polling must pause while #detail-hotswap-uris is focused");

    // Move focus to an element outside drawerEl via focusout -> deferred render flushes immediately on microtask!
    const drawerNode = findNode(detailMount, (n) => n.classList.contains("detail-drawer"));
    activeElement = outsideInput;
    await drawerNode.dispatch("focusout", { target: hsUrisTa, relatedTarget: outsideInput });
    await flushMicrotasks();
    assert.ok(
      collectText(detailMount).includes("FocusAllTabs-UrisUpdated"),
      "W-6: focusout to element outside drawer must flush deferred render cleanly"
    );

    // Negative check: focusing a tab button or input outside drawer does NOT pause polling.
    const tabBtn = findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "uris");
    const getsBeforeTabFocus = taskGetCount;
    activeElement = tabBtn;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.ok(taskGetCount > getsBeforeTabFocus, "W-6: focusing a tab button must NOT pause polling");

    const getsBeforeOutsideFocus = taskGetCount;
    activeElement = outsideInput;
    for (const fn of intervals.values()) fn();
    await flushMicrotasks();
    assert.ok(taskGetCount > getsBeforeOutsideFocus, "W-6: focusing an input outside drawerEl must NOT pause polling");
    activeElement = null;
  }

  // === W-7: 0-byte completed file renders 100% in Files tab & Number.isFinite guards in detail.js & tasks.js ===
  {
    const completedZeroFileTask = mkTask("000000000000w701", {
      state: "completed",
      progress: { total_length: 0, completed_length: 0, uploaded_length: 0 },
      files: [
        { index: 0, path: "empty.txt", length: 0, completed_length: 0, selected: true, priority: 0 },
        { index: 1, path: "full.bin", length: 100, completed_length: 100, selected: true, priority: 0 },
      ],
    });
    const activeZeroFileTask = mkTask("000000000000w702", {
      state: "active",
      progress: { total_length: 0, completed_length: 0, uploaded_length: 0 },
      files: [
        { index: 0, path: "pending.txt", length: 0, completed_length: 0, selected: true, priority: 0 },
      ],
    });
    const nonFiniteTask = mkTask("000000000000w703", {
      state: "active",
      progress: { total_length: 100, completed_length: Infinity, uploaded_length: 0 },
      files: [
        { index: 0, path: "inf-comp.bin", length: 100, completed_length: Infinity, selected: true, priority: 0 },
        { index: 1, path: "inf-total.bin", length: Infinity, completed_length: 50, selected: true, priority: 0 },
        { index: 2, path: "inf-both.bin", length: Infinity, completed_length: Infinity, selected: true, priority: 0 },
        { index: 3, path: "neginf.bin", length: -Infinity, completed_length: 50, selected: true, priority: 0 },
      ],
    });
    const nonFiniteTotalTask = mkTask("000000000000w704", {
      state: "active",
      progress: { total_length: Infinity, completed_length: 50, uploaded_length: 0 },
    });

    for (const tk of [completedZeroFileTask, activeZeroFileTask, nonFiniteTask, nonFiniteTotalTask]) {
      tasksById.set(tk.id, tk);
    }

    // Files tab 0-byte completed file -> 100%, active 0-byte file -> 0%.
    detailMod.open(completedZeroFileTask.id);
    await flushMicrotasks();
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
    await flushMicrotasks();
    const compFileRows = findAllNodes(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "TR");
    assert.deepEqual(
      compFileRows.map((tr) => tr.children[3].textContent),
      ["100%", "100%"],
      "W-7: 0-byte file in completed task must render 100% in Files tab"
    );

    detailMod.open(activeZeroFileTask.id);
    await flushMicrotasks();
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
    await flushMicrotasks();
    const activeFileRows = findAllNodes(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "TR");
    assert.deepEqual(
      activeFileRows.map((tr) => tr.children[3].textContent),
      ["0%"],
      "W-7: 0-byte file in active task must still render 0% in Files tab"
    );

    // detail.js non-finite guards on Overview bar & Files tab.
    detailMod.open(nonFiniteTask.id);
    await flushMicrotasks();
    assert.equal(
      findNode(detailMount, (n) => n.classList.contains("progress-fill")).style.width,
      "0.00%",
      "W-7: detail.js Overview bar must guard non-finite completed_length=Infinity to 0.00%"
    );
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
    await flushMicrotasks();
    const infFileRows = findAllNodes(findNode(detailMount, (n) => n.tagName === "TBODY"), (n) => n.tagName === "TR");
    assert.deepEqual(
      infFileRows.map((tr) => tr.children[3].textContent),
      ["0%", "0%", "0%", "0%"],
      "W-7: detail.js Files tab must guard Infinity/-Infinity inputs to 0%"
    );

    // tasks.js non-finite guards on Task Card & SSE task:progress.
    ctx.kakera.state.tasks = [nonFiniteTask, nonFiniteTotalTask];
    ctx.kakera.state.tasksTotal = 2;
    tasksMod.onStateChange(ctx.kakera.state);
    const cardInfComp = findNode(tasksMount, (n) => n.getAttribute("data-task-id") === nonFiniteTask.id);
    const cardInfTotal = findNode(tasksMount, (n) => n.getAttribute("data-task-id") === nonFiniteTotalTask.id);
    assert.equal(
      findNode(cardInfComp, (n) => n.classList.contains("task-progress-pct")).textContent,
      "0%",
      "W-7: tasks.js must guard completed_length=Infinity to 0%"
    );
    assert.equal(
      findNode(cardInfComp, (n) => n.classList.contains("progress-fill")).style.width,
      "0.00%",
      "W-7: tasks.js progress bar must guard completed_length=Infinity to 0.00%"
    );
    assert.equal(
      findNode(cardInfTotal, (n) => n.classList.contains("task-progress-pct")).textContent,
      "0%",
      "W-7: tasks.js must guard total_length=Infinity to 0%"
    );

    ctx.kakera.bus.emit("task:progress", {
      task_id: nonFiniteTask.id,
      progress: { total_length: 100, completed_length: Infinity },
      metrics: { download_speed: 0, upload_speed: 0, connections: 0 },
    });
    assert.equal(
      findNode(cardInfComp, (n) => n.classList.contains("task-progress-pct")).textContent,
      "0%",
      "W-7: tasks.js SSE task:progress must guard Infinity to 0%"
    );
  }

  detailMod.close();
}

async function main() {
  await testEndToEndApiClient403ToDetail();
  await testW5W6W7W8Regressions();
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

const relocateConfigValidatorsAndWidgetNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

class FakeClassList {
  constructor(el) { this._el = el; }
  _parts() { return String(this._el.className || "").split(/\s+/).filter(Boolean); }
  contains(c) { return this._parts().includes(c); }
  add(...cs) { const s = new Set(this._parts()); cs.forEach((c) => c && s.add(c)); this._el.className = [...s].join(" "); }
  remove(...cs) { const s = new Set(this._parts()); cs.forEach((c) => s.delete(c)); this._el.className = [...s].join(" "); }
  toggle(c, force) { const next = force === undefined ? !this.contains(c) : Boolean(force); if (next) this.add(c); else this.remove(c); return next; }
}

class FakeEl {
  constructor(tag) {
    this.nodeType = 1;
    this.tagName = String(tag || "div").toUpperCase();
    this.className = "";
    this.classList = new FakeClassList(this);
    this.children = [];
    this.parentNode = null;
    this._attrs = new Map();
    this._listeners = new Map();
    this._text = "";
    this.value = "";
    this.checked = false;
    this.disabled = false;
    this.type = "";
    this.id = "";
  }
  get textContent() { return this.children.length === 0 ? this._text : this.children.map((c) => c.textContent).join(""); }
  set textContent(v) { this.children = []; this._text = v === undefined || v === null ? "" : String(v); }
  setAttribute(k, v) { this._attrs.set(k, String(v)); if (k === "id") this.id = String(v); if (k === "class") this.className = String(v); }
  getAttribute(k) { return this._attrs.has(k) ? this._attrs.get(k) : null; }
  removeAttribute(k) { this._attrs.delete(k); }
  appendChild(c) { if (!c) return c; c.parentNode = this; this.children.push(c); return c; }
  append(...ns) { for (const n of ns) if (n) this.appendChild(typeof n === "string" ? { nodeType: 3, textContent: n } : n); }
  addEventListener(type, fn) { if (!this._listeners.has(type)) this._listeners.set(type, []); this._listeners.get(type).push(fn); }
  dispatchEvent(ev) { for (const fn of (this._listeners.get(ev.type) || []).slice()) fn(ev); }
  click() { if (!this.disabled) this.dispatchEvent({ type: "click" }); }
  findAll(pred) {
    const out = [];
    const walk = (n) => {
      if (n.nodeType === 1 && pred(n)) out.push(n);
      for (const c of n.children || []) walk(c);
    };
    walk(this);
    return out;
  }
}

const sandbox = {
  console, Date, Math, URL, TextEncoder, Intl,
  document: {
    activeElement: null,
    createElement: (tag) => new FakeEl(tag),
    createDocumentFragment: () => new FakeEl("fragment"),
    getElementById: () => null,
  },
  Element: FakeEl,
  kakera: {
    t: (_k, _p, fb) => (fb !== undefined ? String(fb) : ""),
    formatBytes: (n) => String(n) + " B",
  },
};
sandbox.globalThis = sandbox;
sandbox.window = sandbox;
const ctx = vm.createContext(sandbox);
for (const rel of ["js/config-validators.js", "js/config-widgets.js"]) {
  vm.runInContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
}

const V = sandbox.kakeraConfigValidators;
const W = sandbox.kakeraConfigWidgets;

// 1. Validate all 7 scalar automation.relocate.* fields.
const fSpec = (key, value_kind, extra) => Object.assign({ key, value_kind, enum_values: [] }, extra || {});
assert.equal(V.validateField(fSpec("automation.relocate.enabled", "bool"), true).ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.poll_interval", "duration"), "15s").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.poll_interval", "duration"), "500ms").error.key, "cfg.err.durationOutOfRange");
assert.equal(V.validateField(fSpec("automation.relocate.poll_interval", "duration"), "25h").error.key, "cfg.err.durationOutOfRange");
assert.equal(V.validateField(fSpec("automation.relocate.event_debounce", "duration"), "0s").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.event_debounce", "duration"), "5m").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.event_debounce", "duration"), "6m").error.key, "cfg.err.durationOutOfRange");
assert.equal(V.validateField(fSpec("automation.relocate.settle_delay", "duration"), "0s").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.settle_delay", "duration"), "10m").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.settle_delay", "duration"), "11m").error.key, "cfg.err.durationOutOfRange");
assert.equal(V.validateField(fSpec("automation.relocate.http_timeout", "duration"), "1s").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.http_timeout", "duration"), "5m").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.http_timeout", "duration"), "0s").error.key, "cfg.err.invalidDuration");
assert.equal(V.validateField(fSpec("automation.relocate.max_response_bytes", "byte_size"), "4M").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.max_response_bytes", "byte_size"), "16M").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.max_response_bytes", "byte_size"), "0").error.key, "cfg.err.byteSizeOutOfRange");
assert.equal(V.validateField(fSpec("automation.relocate.max_response_bytes", "byte_size"), "17M").error.key, "cfg.err.byteSizeOutOfRange");
assert.equal(V.validateField(fSpec("automation.relocate.history_retention_days", "int"), "90").ok, true);
assert.equal(V.validateField(fSpec("automation.relocate.history_retention_days", "int"), "0").error.key, "cfg.err.invalidInt");
assert.equal(V.validateField(fSpec("automation.relocate.history_retention_days", "int"), "3651").error.key, "cfg.err.invalidInt");

// 2. Validate automation.relocate.rules (structured + raw JSON + [REDACTED] header preservation).
const serverRules = [
  {
    id: "sync-http",
    match: { source_prefixes: ["/downloads/src"] },
    locators: [
      {
        type: "http_json",
        url: "https://api.example.local/v1/transfers",
        headers: { Authorization: "[REDACTED]", "X-Client": "kakera" },
        header_env: { "X-Api-Key": "KAKERA_RELOCATE_SECRET_API" },
        extract_spec: { ok_path: "code", ok_equals: 200, extract: [{ path: "dest" }] },
        path_maps: [{ from: "/remote", to: "/data/media" }],
      },
      { type: "local_scan", roots: ["/data/media"], max_depth: 4 },
    ],
  },
];

const draft = V.toRelocateRulesDraft(serverRules);
assert.equal(draft.length, 1);
assert.equal(draft[0].locators[0].headers[0].valueMode, "keep");

const validRes = V.validateRelocateRules(draft, serverRules);
assert.equal(validRes.ok, true, "unchanged draft with [REDACTED] header must pass");
assert.equal(validRes.value[0].locators[0].headers.Authorization, "[REDACTED]");
assert.equal(validRes.value[0].locators[0].header_env["X-Api-Key"], "KAKERA_RELOCATE_SECRET_API");

// Renaming rule ID while keeping [REDACTED] must fail closed.
const renamedDraft = V.cloneValue(draft);
renamedDraft[0].id = "sync-renamed";
assert.equal(V.validateRelocateRules(renamedDraft, serverRules).error.key, "cfg.err.relocateHeaderReenter");

// Reordering http_json locator to index 1 while keeping [REDACTED] must fail closed.
const reorderedDraft = V.cloneValue(draft);
reorderedDraft[0].locators = [reorderedDraft[0].locators[1], reorderedDraft[0].locators[0]];
assert.equal(V.validateRelocateRules(reorderedDraft, serverRules).error.key, "cfg.err.relocateHeaderReenter");

// Changing http_json URL while keeping [REDACTED] must fail closed (anti-credential-exfiltration).
const changedUrlDraft = V.cloneValue(draft);
changedUrlDraft[0].locators[0].url = "https://other.example.invalid/v1/transfers";
assert.equal(V.validateRelocateRules(changedUrlDraft, serverRules).error.key, "cfg.err.relocateHeaderReenter");

// Invalid header_env prefix, empty match, pass-scope placeholder, invalid scan depth, and invalid raw JSON all fail closed.
assert.equal(
  V.validateRelocateRules([{ id: "r1", match: {}, locators: [{ type: "local_scan", roots: ["/data"] }] }], []).error.key,
  "cfg.err.relocateEmptyMatch"
);
assert.equal(
  V.validateRelocateRules(
    [{
      id: "r1",
      match: { categories: ["movies"] },
      locators: [{
        type: "http_json",
        url: "https://api.example.local/v1",
        header_env: { Authorization: "HOME" },
        extract_spec: { extract: [{ path: "dest" }] },
        allowed_roots: ["/data"],
      }],
    }],
    []
  ).error.key,
  "cfg.err.relocateInvalidSecretEnv"
);
assert.equal(
  V.validateRelocateRules(
    [{
      id: "r1",
      match: { categories: ["movies"] },
      locators: [{
        type: "http_json",
        scope: "pass",
        url: "https://api.example.local/v1/{{task.id}}",
        extract_spec: { extract: [{ path: "dest" }] },
        allowed_roots: ["/data"],
      }],
    }],
    []
  ).error.key,
  "cfg.err.relocateLocatorInvalid"
);
assert.equal(
  V.validateRelocateRules(
    [{ id: "r1", match: { categories: ["movies"] }, locators: [{ type: "local_scan", roots: ["/data"], max_depth: 33 }] }],
    []
  ).error.key,
  "cfg.err.relocateInvalidScanDepth"
);
assert.equal(V.validateRelocateRules("{bad-json", []).error.key, "cfg.err.invalidJson");
assert.equal(V.validateRelocateRules("{}", []).error.key, "cfg.err.relocateRulesMustBeArray");
assert.equal(V.validateRelocateRules(JSON.stringify(serverRules), serverRules).ok, true);

// 3. Structured card editor + Raw JSON mode toggle widget interaction.
assert.equal(typeof W.JSON_WIDGETS["automation.relocate.rules"], "function");
let working = V.toRelocateRulesDraft(serverRules);
let renderCount = 0;
function renderWidget() {
  return W.buildFieldControl({
    field: { key: "automation.relocate.rules", value_kind: "json", secret_kind: "composite" },
    inputId: "cfg-field-automation.relocate.rules",
    disabled: false,
    errText: "",
    currentVal: working,
    t: (_k, _p, fb) => fb || "",
    kakera: sandbox.kakera,
    getWorkingValue: () => working,
    getServerRawValue: () => serverRules,
    onEdit: (v) => { working = v; },
    onEditAndRender: (v) => { working = v; renderCount++; },
  });
}

const builtCards = renderWidget();
assert.equal(builtCards.element.getAttribute("data-cfg-editor"), "relocate-rules");
assert.equal(builtCards.element.findAll((el) => el.getAttribute("data-cfg-relocate-rule-row") !== null).length, 1);
assert.equal(builtCards.element.findAll((el) => el.getAttribute("data-cfg-relocate-locator-row") !== null).length, 2);

// Add a new rule via button.
const addRuleBtn = builtCards.element.findAll((el) => el.getAttribute("data-cfg-relocate-rule-add") !== null)[0];
assert.ok(addRuleBtn);
addRuleBtn.click();
assert.equal(working.length, 2);
assert.equal(renderCount, 1);

// Toggle to Raw JSON mode and back to Structured Editor mode.
const jsonModeBtn = builtCards.element.findAll((el) => el.getAttribute("data-cfg-relocate-mode") === "json")[0];
assert.ok(jsonModeBtn);
jsonModeBtn.click();
const builtRaw = renderWidget();
const rawTa = builtRaw.element.findAll((el) => el.getAttribute("data-cfg-relocate-raw-json") !== null)[0];
assert.ok(rawTa, "Raw JSON textarea must render in json mode");
const parsedFromTa = JSON.parse(rawTa.value);
assert.equal(parsedFromTa.length, 2);
assert.equal(parsedFromTa[0].locators[0].headers.Authorization, "[REDACTED]");

const cardsModeBtn = builtRaw.element.findAll((el) => el.getAttribute("data-cfg-relocate-mode") === "cards")[0];
assert.ok(cardsModeBtn);
cardsModeBtn.click();
const builtCardsAgain = renderWidget();
assert.equal(builtCardsAgain.element.findAll((el) => el.getAttribute("data-cfg-relocate-rule-row") !== null).length, 2);

// 4. Regression tests for Round 1 review findings:
// 4a. False-dirty check: valuesEqual MUST be true with zero edits on a rule carrying explicit defaults
//     (method: "GET", scope: "pass", format: "json", strip_file_suffixes: true, allow_redirects: false, different JSON key order).
const explicitDefaultRules = [
  {
    id: "explicit-defaults",
    enabled: true,
    match: {
      source_prefixes: ["/downloads/src"],
      protocols: ["bt"],
      states: ["seeding", "error:not_found"],
    },
    source_check: "any_missing",
    verify_mode: "auto",
    locators: [
      {
        type: "http_json",
        scope: "pass",
        method: "GET",
        url: "https://api.example.local/v1/transfers",
        headers: { "X-Client": "kakera", Authorization: "[REDACTED]" },
        header_env: { "X-Api-Key": "KAKERA_RELOCATE_SECRET_API" },
        timeout: "15s",
        allow_redirects: false,
        extract_spec: { extract: [{ path: "dest" }], ok_equals: 200, ok_path: "code" },
        path_maps: [{ from: "/remote", to: "/data/media" }],
        strip_file_suffixes: true,
      },
      {
        type: "file_json",
        path: "/data/moves.json",
        format: "json",
        extract_spec: { extract: [{ path: "dest" }] },
        allowed_roots: ["/data/media"],
        strip_file_suffixes: true,
      },
    ],
    action: { auto_resume: true, resume: true, dry_run: false },
  },
];
const relFieldSchema = fSpec("automation.relocate.rules", "json");
const explicitDraft = V.toRelocateRulesDraft(explicitDefaultRules);
assert.equal(
  V.valuesEqual(relFieldSchema, explicitDraft, explicitDefaultRules),
  true,
  "valuesEqual must be true on initial draft of server rules with explicit defaults"
);
const editedTimeoutDraft = V.toRelocateRulesDraft(explicitDefaultRules);
editedTimeoutDraft[0].locators[0].timeout = "30s";
assert.equal(
  V.valuesEqual(relFieldSchema, editedTimeoutDraft, explicitDefaultRules),
  false,
  "valuesEqual must detect real edit to locator timeout"
);

// 4b. Invalid numeric draft inputs ("4M", "0", "-1", "abc") must NOT be silently dropped; they must fail validation and mark dirty.
for (const badNum of ["4M", "0", "-1", "abc"]) {
  const dHttpResp = V.toRelocateRulesDraft(explicitDefaultRules);
  dHttpResp[0].locators[0].max_response_bytes = badNum;
  assert.equal(V.valuesEqual(relFieldSchema, dHttpResp, explicitDefaultRules), false, "bad max_response_bytes must be dirty: " + badNum);
  assert.equal(V.validateRelocateRules(dHttpResp, explicitDefaultRules).error.key, "cfg.err.relocateLocatorInvalid", "max_response_bytes must reject " + badNum);

  const dHttpReqs = V.toRelocateRulesDraft(explicitDefaultRules);
  dHttpReqs[0].locators[0].max_requests_per_pass = badNum;
  assert.equal(V.validateRelocateRules(dHttpReqs, explicitDefaultRules).error.key, "cfg.err.relocateLocatorInvalid", "max_requests_per_pass must reject " + badNum);

  const dFileBytes = V.toRelocateRulesDraft(explicitDefaultRules);
  dFileBytes[0].locators[1].max_bytes = badNum;
  assert.equal(V.validateRelocateRules(dFileBytes, explicitDefaultRules).error.key, "cfg.err.relocateLocatorInvalid", "file max_bytes must reject " + badNum);

  const dFileLines = V.toRelocateRulesDraft(explicitDefaultRules);
  dFileLines[0].locators[1].max_lines = badNum;
  assert.equal(V.validateRelocateRules(dFileLines, explicitDefaultRules).error.key, "cfg.err.relocateLocatorInvalid", "file max_lines must reject " + badNum);
}

// 4c. Switching HTTP method POST (with body_json_text) -> GET must NOT trap user with hidden body_json validation error.
const postDraft = V.toRelocateRulesDraft([
  {
    id: "post-to-get",
    match: { categories: ["movies"] },
    locators: [
      {
        type: "http_json",
        method: "POST",
        url: "https://api.example.local/v1/query",
        body_json: { limit: 10 },
        extract_spec: { extract: [{ path: "dest" }] },
        allowed_roots: ["/data"],
      },
    ],
  },
]);
assert.equal(V.validateRelocateRules(postDraft, []).ok, true);
// Even if body_json_text still holds text when method flips to GET, validator ignores hidden body and succeeds cleanly.
const flippedToGet = V.cloneValue(postDraft);
flippedToGet[0].locators[0].method = "GET";
const flippedRes = V.validateRelocateRules(flippedToGet, []);
assert.equal(flippedRes.ok, true, "switching POST -> GET must not fail on hidden body_json_text");
assert.equal(Object.prototype.hasOwnProperty.call(flippedRes.value[0].locators[0], "body_json"), false);
// And switching via the widget select control clears body_json_text directly.
working = V.cloneValue(postDraft);
const postWidget = renderWidget();
const methodSel = postWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-loc-method") === "0:0")[0];
assert.ok(methodSel);
methodSel.value = "GET";
methodSel.dispatchEvent({ type: "change" });
assert.equal(working[0].locators[0].method, "GET");
assert.equal(working[0].locators[0].body_json_text, "");

// 4d. Duplicate keys in header_env (case-insensitive) and query_env (exact) draft rows must fail closed instead of silently overwriting.
const dupHdrEnvDraft = V.toRelocateRulesDraft(explicitDefaultRules);
dupHdrEnvDraft[0].locators[0].header_env = [
  { key: "X-Api-Key", value: "KAKERA_RELOCATE_SECRET_A" },
  { key: "x-api-key", value: "KAKERA_RELOCATE_SECRET_B" },
];
assert.equal(V.validateRelocateRules(dupHdrEnvDraft, explicitDefaultRules).error.key, "cfg.err.relocateDuplicateHeader");

const dupQryEnvDraft = V.toRelocateRulesDraft(explicitDefaultRules);
dupQryEnvDraft[0].locators[0].query_env = [
  { key: "token", value: "KAKERA_RELOCATE_SECRET_A" },
  { key: "token", value: "KAKERA_RELOCATE_SECRET_B" },
];
assert.equal(V.validateRelocateRules(dupQryEnvDraft, explicitDefaultRules).error.key, "cfg.err.relocateDuplicateQuery");

// 4e. resetTransientState resets relocateRawJsonMode back to cards mode cleanly.
assert.equal(typeof W.resetTransientState, "function");
const modeBtnToJson = renderWidget().element.findAll((el) => el.getAttribute("data-cfg-relocate-mode") === "json")[0];
modeBtnToJson.click();
assert.equal(renderWidget().element.findAll((el) => el.getAttribute("data-cfg-relocate-raw-json") !== null).length, 1);
W.resetTransientState();
assert.equal(renderWidget().element.findAll((el) => el.getAttribute("data-cfg-relocate-raw-json") !== null).length, 0);

// 5. Commit 2A: 3 vendor-neutral mechanism presets (dry_run: true, header_env only, unique IDs, valid wire rules).
assert.deepEqual(Array.from(V.RELOCATE_PRESETS), ["local_scan", "path_rewrite", "http_fallback_scan"]);
assert.equal(V.uniqueRelocateRuleId("scan-relocate", [{ id: "scan-relocate" }, { id: "scan-relocate-2" }]), "scan-relocate-3");
assert.equal(V.uniqueRelocateRuleId("bad id/name", []), "bad-id-name");
assert.equal(V.uniqueRelocateRuleId("..", []), "relocate-rule");
const longBase = "a".repeat(64);
const longDedup = V.uniqueRelocateRuleId(longBase, [{ id: longBase }]);
assert.equal(longDedup.length <= 64 && longDedup.endsWith("-2"), true, "deduplicated ID must stay <= 64 bytes");

for (const pid of V.RELOCATE_PRESETS) {
  const preset = V.makeRelocatePresetRule(pid, []);
  assert.equal(preset.dry_run, true, "preset " + pid + " must default to dry_run: true");
  assert.equal(V.validateRelocateRules([preset], []).ok, true, "preset " + pid + " must pass validateRelocateRules");
  for (const loc of preset.locators) {
    assert.equal(Array.isArray(loc.headers) ? loc.headers.length : 0, 0, "preset " + pid + " must not embed plaintext headers");
  }
}
const httpPreset = V.makeRelocatePresetRule("http_fallback_scan", []);
assert.equal(httpPreset.locators.length, 2);
assert.equal(httpPreset.locators[0].header_env[0].value, "KAKERA_RELOCATE_SECRET_SERVICE");

// Widget preset buttons append deduplicated dry_run rules.
working = [];
renderCount = 0;
let presetWidget = renderWidget();
for (const pid of ["local_scan", "local_scan", "path_rewrite", "http_fallback_scan"]) {
  const pBtn = presetWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-preset") === pid)[0];
  assert.ok(pBtn, "missing preset button " + pid);
  pBtn.click();
  presetWidget = renderWidget();
}
assert.equal(working.length, 4);
assert.deepEqual(Array.from(working.map((r) => r.id)), ["scan-relocate", "scan-relocate-2", "rewrite-relocate", "http-scan-relocate"]);
assert.equal(working.every((r) => r.dry_run === true), true);
assert.equal(V.validateRelocateRules(working, []).ok, true);

// 6. Commit 2A: parseRelocateImportJson + widget Import JSON panel in Structured and Raw JSON modes.
assert.equal(V.parseRelocateImportJson("", []).error.key, "cfg.ui.relocateImportJsonInvalid");
assert.equal(V.parseRelocateImportJson("{bad", []).error.key, "cfg.ui.relocateImportJsonInvalid");
assert.equal(V.parseRelocateImportJson("[]", []).error.key, "cfg.ui.relocateImportJsonInvalid");
assert.equal(V.parseRelocateImportJson('{"id":"x","locators":[]}', []).error.key, "cfg.ui.relocateImportJsonInvalid");
assert.equal(
  V.parseRelocateImportJson(
    JSON.stringify({ id: "overflow", locators: [{ type: "local_scan", roots: ["/data"] }] }),
    Array.from({ length: 64 }, (_, i) => ({ id: "r" + i }))
  ).error.key,
  "cfg.err.relocateTooManyRules"
);
const impSingle = V.parseRelocateImportJson(
  JSON.stringify({ id: "dup", match: { source_prefixes: ["/src"] }, locators: [{ type: "local_scan", roots: ["/dst"] }], action: { dry_run: true } }),
  [{ id: "dup" }]
);
assert.equal(impSingle.ok, true);
assert.equal(impSingle.rules[0].id, "dup-2");
assert.equal(impSingle.rules[0].dry_run, true);
assert.equal(impSingle.wireRules[0].id, "dup-2");
assert.equal(impSingle.renamedIds.length, 1);

const impArr = V.parseRelocateImportJson(
  JSON.stringify([
    { id: "same", match: { source_prefixes: ["/a"] }, locators: [{ type: "local_scan", roots: ["/b"] }] },
    { id: "same", match: { source_prefixes: ["/c"] }, locators: [{ type: "local_scan", roots: ["/d"] }] },
  ]),
  []
);
assert.equal(impArr.ok, true);
assert.deepEqual(Array.from(impArr.rules.map((r) => r.id)), ["same", "same-2"]);

// Structured mode Import JSON appends without overwriting existing rules; invalid input shows inline error.
working = V.toRelocateRulesDraft(serverRules);
let impWidget = renderWidget();
impWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-toggle") === "true")[0].click();
impWidget = renderWidget();
const impInput = impWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-input") === "true")[0];
const impErr = impWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-error") === "true")[0];
const impApply = impWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-apply") === "true")[0];
assert.ok(impInput && impErr && impApply);
impInput.value = "{bad";
impInput.dispatchEvent({ type: "input" });
impApply.click();
assert.equal(impErr.classList.contains("hidden"), false, "invalid import JSON must display inline error");
assert.equal(working.length, 1, "failed import must not alter existing rules");

impInput.value = JSON.stringify({
  id: "sync-http",
  match: { source_prefixes: ["/downloads/new"] },
  locators: [{ type: "local_scan", roots: ["/data/new"] }],
  action: { dry_run: true },
});
impInput.dispatchEvent({ type: "input" });
impApply.click();
assert.equal(working.length, 2, "import in Structured mode must append without clobbering");
assert.equal(working[0].id, "sync-http");
assert.equal(working[1].id, "sync-http-2");

// Raw JSON mode Import JSON preserves existing [REDACTED] header and rejects broken Raw JSON without clobbering.
working = V.serializeRelocateDraftToJson(V.toRelocateRulesDraft(serverRules));
let rawImpWidget = renderWidget();
rawImpWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-mode") === "json")[0].click();
rawImpWidget = renderWidget();
rawImpWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-toggle") === "true")[0].click();
rawImpWidget = renderWidget();
const rawImpIn = rawImpWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-input") === "true")[0];
rawImpIn.value = JSON.stringify({ id: "appended-raw", match: { source_prefixes: ["/s"] }, locators: [{ type: "local_scan", roots: ["/d"] }] });
rawImpIn.dispatchEvent({ type: "input" });
rawImpWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-apply") === "true")[0].click();
const parsedAfterRawImp = JSON.parse(working);
assert.equal(parsedAfterRawImp.length, 2);
assert.equal(parsedAfterRawImp[0].locators[0].headers.Authorization, "[REDACTED]", "Raw JSON append must preserve existing [REDACTED]");
assert.equal(parsedAfterRawImp[1].id, "appended-raw");

// Broken Raw JSON refuses append cleanly without overwriting user's text.
working = "[{broken";
rawImpWidget = renderWidget();
rawImpWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-toggle") === "true")[0].click();
rawImpWidget = renderWidget();
const brokenImpIn = rawImpWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-input") === "true")[0];
const brokenImpErr = rawImpWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-error") === "true")[0];
brokenImpIn.value = JSON.stringify({ id: "x", match: { source_prefixes: ["/s"] }, locators: [{ type: "local_scan", roots: ["/d"] }] });
brokenImpIn.dispatchEvent({ type: "input" });
rawImpWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-import-apply") === "true")[0].click();
assert.equal(brokenImpErr.classList.contains("hidden"), false);
assert.equal(working, "[{broken");
W.resetTransientState();

// 7. Commit 2A: Header Secret Env Vars placed ABOVE plaintext HTTP Headers + safety note.
working = V.toRelocateRulesDraft(serverRules);
const orderWidget = renderWidget();
const orderedNodes = orderWidget.element.findAll(
  (el) =>
    el.getAttribute("data-cfg-relocate-hdrenv-0-0-add") !== null ||
    el.getAttribute("data-cfg-relocate-header-env-note") === "true" ||
    el.getAttribute("data-cfg-relocate-hdr-add") === "0:0"
);
assert.equal(orderedNodes.length, 3);
assert.ok(orderedNodes[0].getAttribute("data-cfg-relocate-hdrenv-0-0-add") !== null, "Header Secret Env Vars must render before HTTP Headers");
assert.equal(orderedNodes[1].getAttribute("data-cfg-relocate-header-env-note"), "true", "Header Env safety note must appear between header_env and headers");
assert.equal(orderedNodes[2].getAttribute("data-cfg-relocate-hdr-add"), "0:0", "Plaintext HTTP Headers must render after Header Secret Env Vars");

// 8. Commit 2A: findRelocatePathOverlaps & computeRelocateEditorHints.
assert.equal(
  V.findRelocatePathOverlaps([
    { id: "ok", match: { source_prefixes: ["/data"] }, locators: [{ type: "local_scan", roots: ["/data2/movies"] }] },
  ]).length,
  0,
  "segment boundary /data2 must not false-positive against /data"
);
const ovs = V.findRelocatePathOverlaps([
  {
    id: "bad-posix",
    match: { source_prefixes: ["/data/"] },
    locators: [
      { type: "local_scan", roots: ["/data/movies"] },
      { type: "http_json", path_maps: [{ from: "/v", to: "/data" }] },
    ],
  },
  {
    id: "bad-win",
    match: { source_prefixes: ["D:\\Media"] },
    locators: [{ type: "path_rewrite", from_prefix: "D:\\Media", to_prefix: "d:/media/movies" }],
  },
]);
assert.equal(ovs.length, 3);
assert.equal(ovs[0].ruleId, "bad-posix");
assert.equal(ovs[2].ruleId, "bad-win");

const hintsBothOff = V.computeRelocateEditorHints(
  [{ id: "r1", enabled: true, match: { source_prefixes: ["/data"] }, locators: [{ type: "local_scan", roots: ["/data/sub"] }] }],
  (k) => (k === "automation.enabled" || k === "automation.relocate.enabled" ? false : undefined),
  "yaml",
  { temporaryMode: false, hasConfigFile: true, isDirty: false }
);
assert.deepEqual(Array.from(hintsBothOff.disabledSwitches), ["automation.enabled", "automation.relocate.enabled"]);
assert.equal(hintsBothOff.yamlShadowRisk, true);
assert.equal(hintsBothOff.pathOverlaps.length, 1);

const hintsDisabledRule = V.computeRelocateEditorHints(
  [{ id: "r1", enabled: false, match: { source_prefixes: ["/a"] }, locators: [{ type: "local_scan", roots: ["/b"] }] }],
  () => false,
  "default",
  { temporaryMode: true, hasConfigFile: true, isDirty: true }
);
assert.equal(hintsDisabledRule.disabledSwitches.length, 0, "disabled-only rules must not warn about disabled switches");
assert.equal(hintsDisabledRule.yamlShadowRisk, false, "temporary override must suppress YAML shadow warning");

// 9. Commit 2A: computeRelocatePreserveSig + real config-panel.js integration (Bug 1 live badge flip + live hints + subgroup attr).
assert.equal(V.computeRelocatePreserveSig(V.toRelocateRulesDraft(serverRules), serverRules), "1-,-");
const sigUrlChanged = V.toRelocateRulesDraft(serverRules);
sigUrlChanged[0].locators[0].url = "https://changed.example/v1";
assert.equal(V.computeRelocatePreserveSig(sigUrlChanged, serverRules), "0-,-");

let preserveCallbacks = 0;
const preserveWidget = W.buildFieldControl({
  field: { key: "automation.relocate.rules", value_kind: "json", secret_kind: "composite" },
  inputId: "cfg-field-automation.relocate.rules",
  disabled: false,
  errText: "",
  currentVal: V.toRelocateRulesDraft(serverRules),
  t: (_k, _p, fb) => fb || "",
  kakera: sandbox.kakera,
  getWorkingValue: () => V.toRelocateRulesDraft(serverRules),
  getServerRawValue: () => serverRules,
  onEdit: () => {},
  onEditAndRender: () => {},
  onEditCheckPreserve: () => { preserveCallbacks++; },
});
const ruleIdIn = preserveWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-rule-id") === "0")[0];
const locUrlIn = preserveWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-loc-url") === "0:0")[0];
const hdrNameIn = preserveWidget.element.findAll((el) => el.getAttribute("data-cfg-relocate-hdr-name") === "0:0:0")[0];
ruleIdIn.value = "renamed"; ruleIdIn.dispatchEvent({ type: "input" });
locUrlIn.value = "https://other.example"; locUrlIn.dispatchEvent({ type: "input" });
hdrNameIn.value = "X-Other"; hdrNameIn.dispatchEvent({ type: "input" });
assert.equal(preserveCallbacks, 3, "rule.id, loc.url, and hdr.name must all route through onEditCheckPreserve");

// End-to-end config-panel.js verification for cfg-automation: Bug 1 live badge flip, live hints, and data-cfg-subgroup.
(async () => {
  const panelSnap = {
    has_secret: true,
    config_file: "/etc/kakera/kakera.yaml",
    values: {
      automation: {
        enabled: false,
        relocate: {
          enabled: false,
          rules: serverRules,
        },
      },
    },
    sources: {
      "automation.enabled": "default",
      "automation.relocate.enabled": "default",
      "automation.relocate.rules": "yaml",
    },
    schema: {
      version: 1,
      sections: ["automation"],
      fields: [
        { key: "automation.enabled", section: "automation", tier: "tier2", value_kind: "bool", default: false },
        { key: "automation.relocate.enabled", section: "automation", tier: "tier2", value_kind: "bool", default: false },
        { key: "automation.relocate.rules", section: "automation", tier: "tier2", value_kind: "json", has_secret: true, secret_kind: "composite", privileged: true, default: [] },
      ],
    },
    db_overrides: [],
    runtime_overrides: [],
    pending_fields: [],
  };

  let panelTree = null;
  const panelSandbox = {
    console, Date, Math, URL, TextEncoder, Intl, Set, Map, Promise, setTimeout, clearTimeout,
    document: {
      activeElement: null,
      createElement: (tag) => {
        const el = new FakeEl(tag);
        el.focus = () => { panelSandbox.document.activeElement = el; };
        return el;
      },
      createDocumentFragment: () => new FakeEl("fragment"),
      getElementById: (id) => (panelTree ? panelTree.findAll((n) => n.id === id)[0] || null : null),
    },
    Element: FakeEl,
    kakera: {
      state: { capabilities: { apiV1: true, hasRuntimeConfig: true, hasConfigReload: false } },
      apiFetch: async () => panelSnap,
      t: (_k, params, fb) => {
        let s = String(fb || "");
        if (params) for (const [k, v] of Object.entries(params)) s = s.replaceAll("{" + k + "}", String(v));
        return s;
      },
      showToast: () => {},
      formatBytes: (n) => String(n) + " B",
      formatErrorDetail: (e) => String((e && e.message) || ""),
    },
  };
  panelSandbox.globalThis = panelSandbox;
  panelSandbox.window = panelSandbox;
  const pCtx = vm.createContext(panelSandbox);
  for (const rel of ["js/config-validators.js", "js/config-widgets.js", "js/config-panel.js"]) {
    vm.runInContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), pCtx, { filename: rel });
  }
  const panel = panelSandbox.kakeraConfigPanel.create({
    kakera: panelSandbox.kakera,
    isActive: () => true,
    getActiveSection: () => "cfg-automation",
    requestRender: () => { panelTree = panel.renderSection("cfg-automation"); },
    requestChromeRender: () => {},
    navigateSection: () => {},
    suppressRemoteChange: () => {},
  });
  panel.ensureLoaded(true);
  for (let i = 0; i < 6; i++) await Promise.resolve();
  panelTree = panel.renderSection("cfg-automation");

  assert.equal(panelTree.findAll((n) => n.getAttribute("data-cfg-subgroup") === "automation-relocate").length, 1);

  const hintSwitch = () => panelTree.findAll((n) => n.getAttribute("data-cfg-relocate-hint") === "switches");
  const hintYaml = () => panelTree.findAll((n) => n.getAttribute("data-cfg-relocate-hint") === "yaml-shadow");
  const hintOverlap = () => panelTree.findAll((n) => n.getAttribute("data-cfg-relocate-hint") === "path-overlap");
  assert.equal(hintSwitch().length, 1);
  assert.ok(hintSwitch()[0].textContent.includes("automation.enabled") && hintSwitch()[0].textContent.includes("automation.relocate.enabled"));
  assert.equal(hintYaml().length, 1);
  assert.equal(hintOverlap().length, 0);

  // Toggling both switches clears switch hint live in-place.
  const autoCb = panelTree.findAll((n) => n.getAttribute("data-cfg-input") === "automation.enabled")[0];
  autoCb.checked = true; autoCb.dispatchEvent({ type: "change" });
  assert.equal(hintSwitch().length, 1);
  assert.ok(!hintSwitch()[0].textContent.includes("automation.enabled") && hintSwitch()[0].textContent.includes("automation.relocate.enabled"));
  const relCb = panelTree.findAll((n) => n.getAttribute("data-cfg-input") === "automation.relocate.enabled")[0];
  relCb.checked = true; relCb.dispatchEvent({ type: "change" });
  assert.equal(hintSwitch().length, 0);

  // Typing an overlapping scan root displays path-overlap hint live.
  const scanRootsEl = panelTree.findAll((n) => n.getAttribute("data-cfg-relocate-loc-roots") === "0:1")[0];
  scanRootsEl.value = "/downloads/src/sub";
  scanRootsEl.dispatchEvent({ type: "input" });
  assert.equal(hintOverlap().length, 1);
  assert.ok(hintOverlap()[0].textContent.includes("/downloads/src/sub"));

  // Bug 1: First keystroke editing loc.url flips "Saved (hidden)" -> "Re-entry required" LIVE while preserving focus.
  const urlEl = panelTree.findAll((n) => n.getAttribute("data-cfg-relocate-loc-url") === "0:0")[0];
  urlEl.focus();
  assert.equal(panelTree.findAll((n) => n.classList.contains("proxy-saved-badge")).length, 1);
  urlEl.value = "https://other.example/v1/transfers";
  urlEl.dispatchEvent({ type: "input" });
  assert.equal(panelTree.findAll((n) => n.classList.contains("proxy-saved-badge")).length, 0, "Saved badge must flip on first URL keystroke");
  assert.ok(panelTree.findAll((n) => n.classList.contains("badge-warn")).some((n) => n.textContent.includes("Re-entry required")));
  assert.equal(panelSandbox.document.activeElement && panelSandbox.document.activeElement.id, urlEl.id, "focus must be preserved on URL input");

  // Reverting URL back restores "Saved (hidden)" LIVE.
  const urlEl2 = panelTree.findAll((n) => n.getAttribute("data-cfg-relocate-loc-url") === "0:0")[0];
  urlEl2.value = "https://api.example.local/v1/transfers";
  urlEl2.dispatchEvent({ type: "input" });
  assert.equal(panelTree.findAll((n) => n.classList.contains("proxy-saved-badge")).length, 1, "Reverting URL must restore Saved badge live");

  // Bug 1 also preserves focus and flips badge live on hdr.name and rule.id edits.
  const hdrEl = panelTree.findAll((n) => n.getAttribute("data-cfg-relocate-hdr-name") === "0:0:0")[0];
  assert.ok(hdrEl && hdrEl.id, "relocate header name input must have an id for focus preservation");
  hdrEl.focus();
  hdrEl.value = "X-Changed";
  hdrEl.dispatchEvent({ type: "input" });
  assert.equal(panelTree.findAll((n) => n.classList.contains("proxy-saved-badge")).length, 0);
  assert.equal(panelSandbox.document.activeElement && panelSandbox.document.activeElement.id, hdrEl.id, "focus must be preserved on hdr.name input");
  const hdrEl2 = panelTree.findAll((n) => n.getAttribute("data-cfg-relocate-hdr-name") === "0:0:0")[0];
  hdrEl2.value = "Authorization";
  hdrEl2.dispatchEvent({ type: "input" });
  assert.equal(panelTree.findAll((n) => n.classList.contains("proxy-saved-badge")).length, 1);

  const idEl = panelTree.findAll((n) => n.getAttribute("data-cfg-relocate-rule-id") === "0")[0];
  idEl.focus();
  idEl.value = "sync-http-renamed";
  idEl.dispatchEvent({ type: "input" });
  assert.equal(panelTree.findAll((n) => n.classList.contains("proxy-saved-badge")).length, 0);
  assert.equal(panelSandbox.document.activeElement && panelSandbox.document.activeElement.id, idEl.id, "focus must be preserved on rule.id input");

  // Temporary override suppresses yaml-shadow hint.
  const tempCb = panelTree.findAll((n) => n.getAttribute("data-cfg-action") === "temporary")[0];
  tempCb.checked = true; tempCb.dispatchEvent({ type: "change" });
  assert.equal(hintYaml().length, 0, "temporary override must suppress yaml-shadow hint");

  // Commit 2B unit checks: draftRuleToWire export & hasRelocateRedactedHeaders.
  assert.equal(typeof V.draftRuleToWire, "function");
  assert.equal(typeof V.hasRelocateRedactedHeaders, "function");
  const wireWithRedacted = V.draftRuleToWire(V.toRelocateRulesDraft(serverRules)[0], true);
  assert.equal(V.hasRelocateRedactedHeaders(wireWithRedacted), true);
  assert.equal(V.hasRelocateRedactedHeaders({ id: "clean", locators: [{ type: "http_json", header_env: { Authorization: "KAKERA_RELOCATE_SECRET_X" } }] }), false);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

const relocateAutomationSubtabAndApiClientNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

class FakeClassList {
  constructor(el) { this._el = el; }
  _parts() { return String(this._el.className || "").split(/\s+/).filter(Boolean); }
  contains(c) { return this._parts().includes(c); }
  add(...cs) { const s = new Set(this._parts()); cs.forEach((c) => c && s.add(c)); this._el.className = [...s].join(" "); }
  remove(...cs) { const s = new Set(this._parts()); cs.forEach((c) => s.delete(c)); this._el.className = [...s].join(" "); }
  toggle(c, force) { const next = force === undefined ? !this.contains(c) : Boolean(force); if (next) this.add(c); else this.remove(c); return next; }
}

class FakeEl {
  constructor(tag) {
    this.nodeType = 1;
    this.tagName = String(tag || "div").toUpperCase();
    this.className = "";
    this.classList = new FakeClassList(this);
    this.children = [];
    this.parentNode = null;
    this._attrs = new Map();
    this._listeners = new Map();
    this._text = "";
    this.value = "";
    this.checked = false;
    this.disabled = false;
    this.type = "";
    this.id = "";
    this.title = "";
    this.style = {};
    this.focused = false;
  }
  get textContent() { return this.children.length === 0 ? this._text : this.children.map((c) => c.textContent).join(""); }
  set textContent(v) { this.children = []; this._text = v === undefined || v === null ? "" : String(v); }
  setAttribute(k, v) {
    this._attrs.set(String(k), String(v));
    if (k === "id") this.id = String(v);
    if (k === "class") this.className = String(v);
  }
  getAttribute(k) { return this._attrs.has(String(k)) ? this._attrs.get(String(k)) : null; }
  removeAttribute(k) { this._attrs.delete(String(k)); }
  appendChild(c) { if (!c) return c; c.parentNode = this; this.children.push(c); return c; }
  append(...ns) { for (const n of ns) if (n) this.appendChild(n); }
  replaceChildren(...ns) { this.children = []; for (const n of ns) if (n) this.appendChild(n); }
  addEventListener(type, fn) { if (!this._listeners.has(type)) this._listeners.set(type, []); this._listeners.get(type).push(fn); }
  dispatch(type, evObj) {
    const ev = Object.assign({ type, preventDefault() {}, stopPropagation() {} }, evObj || {});
    for (const fn of (this._listeners.get(type) || []).slice()) fn(ev);
  }
  focus() { this.focused = true; }
  find(pred) {
    if (pred(this)) return this;
    for (const ch of this.children) {
      if (ch && typeof ch.find === "function") {
        const hit = ch.find(pred);
        if (hit) return hit;
      }
    }
    return null;
  }
  findAll(pred) {
    const out = [];
    const walk = (n) => {
      if (n && n.nodeType === 1 && pred(n)) out.push(n);
      for (const ch of (n && n.children) || []) walk(ch);
    };
    walk(this);
    return out;
  }
}

async function flush() {
  for (let i = 0; i < 8; i++) await Promise.resolve();
  await new Promise((r) => setImmediate(r));
}

function makeDeferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

function collectText(node) {
  if (!node) return "";
  if (!node.children || node.children.length === 0) return String(node._text || "");
  return node.children.map(collectText).join(" ");
}

async function testApiClientRelocateMethods() {
  const fetchCalls = [];
  let handler = async () => ({ status: 200, ok: true, text: async () => "{}" });
  const ctx = {
    console, TextEncoder, TextDecoder, URL, URLSearchParams,
    Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    fetch: async (url, init) => {
      fetchCalls.push({ url, init });
      return handler(url, init);
    },
  };
  ctx.globalThis = ctx;
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "api-client.js"), "utf8"), ctx);

  let unauthCount = 0;
  const client = ctx.kakeraApiClient.create({
    getSecret: () => "reloc-secret",
    onUnauthorized: () => { unauthCount++; },
  });

  // 1. getRelocateStatus()
  handler = async () => ({ status: 200, ok: true, text: async () => JSON.stringify({ enabled: true, rules_active: 1, rules: [] }) });
  const st = await client.getRelocateStatus();
  assert.equal(st.rules_active, 1);
  assert.equal(fetchCalls[0].url, "/kakera/api/v1/relocate/status");
  assert.equal(fetchCalls[0].init.method, "GET");
  assert.equal(fetchCalls[0].init.headers.Authorization, "Bearer reloc-secret");

  // 2. reconcileRelocate() with default empty body & explicit body
  handler = async () => ({ status: 200, ok: true, text: async () => JSON.stringify({ evaluated: 2, relocated: 1, items: [] }) });
  await client.reconcileRelocate();
  assert.equal(fetchCalls[1].url, "/kakera/api/v1/relocate/reconcile");
  assert.equal(fetchCalls[1].init.method, "POST");
  assert.equal(fetchCalls[1].init.headers["Content-Type"], "application/json");
  assert.equal(fetchCalls[1].init.body, "{}");

  await client.reconcileRelocate({ rule_id: "r1", dry_run: true, hints: ["/data/lib"] });
  assert.equal(fetchCalls[2].init.body, JSON.stringify({ rule_id: "r1", dry_run: true, hints: ["/data/lib"] }));

  // 3. testRelocateRule() + 403 does not trigger onUnauthorized
  handler = async () => ({
    status: 403,
    ok: false,
    text: async () => JSON.stringify({ code: "forbidden", message: "relocate rule testing requires authenticated caller" }),
  });
  await assert.rejects(
    () => client.testRelocateRule({ rule_id: "r1" }),
    (err) => err && err.status === 403 && err.isForbidden === true && client.isForbiddenError(err) === true
  );
  assert.equal(fetchCalls[3].url, "/kakera/api/v1/relocate/test");
  assert.equal(fetchCalls[3].init.method, "POST");
  assert.equal(unauthCount, 0, "HTTP 403 must not invoke onUnauthorized");

  // 3b. testRelocateRule() passes through preflight_warnings untouched
  handler = async () => ({
    status: 200,
    ok: true,
    text: async () => JSON.stringify({
      rule_id: "r1",
      preflight_warnings: [{ code: "env_var_unset", locator_index: 0, detail: "KAKERA_RELOCATE_SECRET_API unset" }],
      tasks: [],
    }),
  });
  const pfResp = await client.testRelocateRule({ rule_id: "r1" });
  assert.equal(Array.isArray(pfResp.preflight_warnings), true);
  assert.equal(pfResp.preflight_warnings.length, 1);
  assert.equal(pfResp.preflight_warnings[0].code, "env_var_unset");

  // 4. listRelocateHistory() query encoding (empty, partial, full, URLSearchParams)
  handler = async () => ({ status: 200, ok: true, text: async () => JSON.stringify({ total: 0, limit: 25, offset: 0, items: [] }) });
  await client.listRelocateHistory();
  assert.equal(fetchCalls[5].url, "/kakera/api/v1/relocate/history");

  await client.listRelocateHistory({ rule_id: "media/1", task_id: "", action: "relocated", limit: 25, offset: 50 });
  assert.equal(fetchCalls[6].url, "/kakera/api/v1/relocate/history?rule_id=media%2F1&action=relocated&limit=25&offset=50");

  const usp = new URLSearchParams({ action: "error", limit: "10" });
  await client.listRelocateHistory(usp);
  assert.equal(fetchCalls[7].url, "/kakera/api/v1/relocate/history?action=error&limit=10");
}

async function testStatusRelocateMetricsRender() {
  const registered = new Map();
  const root = new FakeEl("section");
  root.id = "view-status";

  const promText = [
    "kakera_automation_relocate_rules_active 2",
    "kakera_automation_relocate_runs_total 15",
    "kakera_automation_relocate_relocated_total 7",
    "kakera_automation_relocate_ambiguous_total 1",
    "kakera_automation_relocate_settling_total 2",
    "kakera_automation_relocate_errors_total 0",
  ].join("\n");

  const ctx = {
    console, Date, Math, URL, URLSearchParams, TextEncoder, Number, String, Boolean, Array, Object, Error, Map, Set, Promise,
    isNaN, isFinite, setInterval: () => 1, clearInterval: () => {},
    Element: FakeEl,
    Node: FakeEl,
    document: {
      hidden: false,
      createElement: (tag) => new FakeEl(tag),
      getElementById: (id) => (id === "view-status" ? root : null),
    },
    fetch: async () => ({
      ok: true,
      status: 200,
      headers: { get: () => "application/json" },
      json: async () => ({ status: "ok" }),
    }),
    kakera: {
      register: (name, mod) => registered.set(name, mod),
      t: (_k, params, fb) => {
        let s = String(fb || "");
        if (params) for (const [k, v] of Object.entries(params)) s = s.replaceAll("{" + k + "}", String(v));
        return s;
      },
      state: {
        connected: true,
        apiAvailable: true,
        capabilities: { apiV1: true, hasMetrics: true, protocols: ["bt"], features: ["metrics"] },
        globalStat: { counts: {} },
      },
      api: { getText: async () => promText },
      bus: { on: () => () => {} },
    },
  };
  ctx.globalThis = ctx;
  ctx.window = ctx;
  vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "status.js"), "utf8"), ctx);

  const statusMod = registered.get("status");
  // Relocate-only metrics must still return non-null automation metrics object!
  const onlyReloc = statusMod.extractAutomationMetrics(statusMod.parsePrometheusText(promText));
  assert.ok(onlyReloc && onlyReloc.relocatePresent === true);
  assert.equal(onlyReloc.relocateRulesActive, 2);
  assert.equal(onlyReloc.relocateRunsTotal, 15);
  assert.equal(onlyReloc.relocate.relocated, 7);
  assert.equal(onlyReloc.relocate.ambiguous, 1);
  assert.equal(onlyReloc.relocate.settling, 2);
  assert.equal(onlyReloc.relocate.errors, 0);

  statusMod.mount(root);
  statusMod.onViewActivate("status");
  await flush();

  const autoGroup = root.find((n) => n.getAttribute("data-metrics-group") === "automation");
  assert.ok(autoGroup, "Status panel must render automation metrics group for relocate metrics");
  const txt = collectText(autoGroup);
  assert.ok(txt.includes("Active Relocate Rules"), "missing Active Relocate Rules card: " + txt);
  assert.ok(txt.includes("Relocate Runs"), "missing Relocate Runs card: " + txt);
  assert.ok(txt.includes("Relocated: 7 | Ambiguous: 1 | Settling: 2 | Error: 0"), "missing relocate breakdown subtext: " + txt);
  statusMod.onViewDeactivate("status");
}

async function testRelocateSubtabEndToEnd() {
  const fetchCalls = [];
  let nextTestResp = null;
  let nextReconcileDeferred = null;
  let nextHistoryResp = null;

  const xssPayload = "<img src=x onerror=alert(1)>";
  const statusPayload = {
    enabled: true,
    relocate_enabled: true,
    running: true,
    poll_interval: "15s",
    event_debounce: "2s",
    settle_delay: "5s",
    rules_active: 2,
    runs_total: 12,
    relocated_total: 5,
    ambiguous_total: 1,
    settling_total: 1,
    errors_total: 1,
    last_run_at: "2026-12-29T16:00:00Z",
    rules: [
      {
        id: "media-sync",
        enabled: true,
        source_check: "any_missing",
        verify_mode: "auto",
        dry_run: false,
        locator_count: 2,
        last_run_at: "2026-12-29T16:00:00Z",
        last_error: "",
        relocated_total: 5,
        ambiguous_total: 0,
        settling_total: 1,
        errors_total: 0,
      },
      {
        id: "xss-rule-" + xssPayload,
        enabled: false,
        source_check: "all_missing",
        verify_mode: "quick_hash",
        dry_run: true,
        locator_count: 1,
        last_run_at: "2026-12-29T15:55:00Z",
        last_error: "boom " + xssPayload,
        relocated_total: 0,
        ambiguous_total: 1,
        settling_total: 0,
        errors_total: 1,
      },
    ],
  };

  const defaultHistoryPage = {
    total: 30,
    limit: 25,
    offset: 0,
    items: [
      {
        id: 1,
        rule_id: "media-sync",
        task_id: "00000000000000aa",
        task_name: "Linux ISO " + xssPayload,
        protocol: "bt",
        from_dir: "/downloads/src",
        to_dir: "/data/isos",
        locator_kind: "http_json",
        locator_index: 0,
        verify_mode: "quick_hash",
        action: "relocated",
        detail: "ok " + xssPayload,
        processed_at: "2026-12-29T16:00:01Z",
      },
    ],
  };

  let tree = null;
  let navigatedSection = "";
  let openedTaskId = "";
  let authDialogOpened = 0;
  const toasts = [];

  const ctx = {
    console, Date, Math, URL, URLSearchParams, TextEncoder, TextDecoder,
    Number, String, Boolean, Array, Object, Error, Map, Set, Promise, JSON,
    encodeURIComponent, decodeURIComponent, isNaN, isFinite,
    document: {
      createElement: (tag) => new FakeEl(tag),
      getElementById: (id) => (tree ? tree.find((n) => n.id === id) : null),
    },
    fetch: async (url, init) => {
      fetchCalls.push({ url, init });
      const method = (init && init.method) || "GET";
      if (url === "/kakera/api/v1/relocate/status" && method === "GET") {
        return { status: 200, ok: true, text: async () => JSON.stringify(statusPayload) };
      }
      if (url.startsWith("/kakera/api/v1/relocate/history") && method === "GET") {
        const page = nextHistoryResp || defaultHistoryPage;
        return { status: 200, ok: true, text: async () => JSON.stringify(page) };
      }
      if (url === "/kakera/api/v1/relocate/reconcile" && method === "POST") {
        if (nextReconcileDeferred) return nextReconcileDeferred.promise;
        const reqBody = JSON.parse(init.body || "{}");
        return {
          status: 200,
          ok: true,
          text: async () => JSON.stringify({
            evaluated: 2,
            relocated: reqBody.dry_run ? 0 : 1,
            dry_run: reqBody.dry_run ? 1 : 0,
            ambiguous: 0,
            settling: 0,
            errors: 0,
            items: [{
              rule_id: reqBody.rule_id || "media-sync",
              task_id: "00000000000000aa",
              task_name: "Linux ISO",
              from_dir: "/downloads/src",
              to_dir: "/data/isos",
              locator_kind: "http_json",
              locator_index: 0,
              verify_mode: "quick_hash",
              action: reqBody.dry_run ? "dry_run" : "relocated",
              detail: "",
            }],
          }),
        };
      }
      if (url === "/kakera/api/v1/relocate/test" && method === "POST") {
        if (typeof nextTestResp === "function") return nextTestResp(url, init);
        return nextTestResp || { status: 200, ok: true, text: async () => JSON.stringify({ rule_id: "media-sync", tasks: [] }) };
      }
      if (url === "/kakera/api/v1/watch/status") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ enabled: true, watch_enabled: true, dirs: [] }) };
      }
      if (url.startsWith("/kakera/api/v1/watch/history")) {
        return { status: 200, ok: true, text: async () => JSON.stringify({ total: 0, limit: 25, offset: 0, items: [] }) };
      }
      return { status: 200, ok: true, text: async () => "{}" };
    },
  };
  ctx.globalThis = ctx;
  ctx.window = ctx;

  for (const rel of ["js/api-client.js", "js/automation-relocate.js", "js/automation.js"]) {
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
  }

  const R = ctx.kakeraAutomationRelocate;
  assert.ok(R && typeof R.buildRelocateTestPayload === "function");

  // Pure helper unit tests: sample_response (JSON object, array, NDJSON, invalid, NUL) & hints
  assert.equal(R.parseRelocateSampleResponse("").empty, true);
  assert.equal(R.parseRelocateSampleResponse('{"code":200,"data":[]}').format, "json");
  assert.equal(R.parseRelocateSampleResponse('[{"dst":"/data/a"}]').format, "json");
  const ndRes = R.parseRelocateSampleResponse('{"dst":"/data/a"}\n{"dst":"/data/b"}\n');
  assert.equal(ndRes.ok, true);
  assert.equal(ndRes.format, "ndjson");
  assert.equal(typeof ndRes.value, "string");
  assert.equal(R.parseRelocateSampleResponse("{broken").ok, false);
  assert.equal(R.parseRelocateSampleResponse('{"a":1}\n{bad}').ok, false);
  assert.equal(R.parseRelocateSampleResponse("abc\u0000def").ok, false);

  assert.equal(R.parseRelocateHintsText("/data/a\n\n  /data/b  \n").hints.length, 2);
  assert.equal(R.parseRelocateHintsText(Array(65).fill("/data/x").join("\n")).error.key, "automation.relocateErrTooManyHints");

  assert.equal(R.buildRelocateTestPayload({ mode: "saved", ruleId: "" }).error.key, "automation.relocateErrSelectRule");
  assert.equal(R.buildRelocateTestPayload({ mode: "draft", draftJson: "" }).error.key, "automation.relocateErrDraftRequired");
  assert.equal(R.buildRelocateTestPayload({ mode: "draft", draftJson: "{bad" }).error.key, "automation.relocateErrDraftInvalidJson");
  assert.equal(R.buildRelocateTestPayload({ mode: "draft", draftJson: "[]" }).error.key, "automation.relocateErrDraftMustBeObject");
  assert.equal(R.buildRelocateTestPayload({ mode: "draft", draftJson: '{"locators":[{}]}' }).error.key, "automation.relocateErrDraftIdRequired");
  assert.equal(R.buildRelocateTestPayload({ mode: "draft", draftJson: '{"id":"r1","locators":[]}' }).error.key, "automation.relocateErrDraftLocatorsRequired");

  const validDraftBuild = R.buildRelocateTestPayload({
    mode: "draft",
    draftJson: JSON.stringify({ id: "d1", match: { categories: ["movies"] }, locators: [{ type: "local_scan", roots: ["/data"] }] }),
    taskId: "00000000000000aa",
    hintsText: "/data/movies/item1\n/data/movies/item2",
    sampleResponseText: '{"dst":"/data/a"}\n{"dst":"/data/b"}',
  });
  assert.equal(validDraftBuild.ok, true);
  assert.equal(validDraftBuild.payload.rule.id, "d1");
  assert.equal(validDraftBuild.payload.task_id, "00000000000000aa");
  assert.deepEqual(Array.from(validDraftBuild.payload.hints), ["/data/movies/item1", "/data/movies/item2"]);
  assert.equal(validDraftBuild.payload.sample_response, '{"dst":"/data/a"}\n{"dst":"/data/b"}');

  // Wire full automation module with real api-client
  const apiClient = ctx.kakeraApiClient.create({ getSecret: () => "tok" });
  const fakeKakera = {
    state: { capabilities: { apiV1: true, hasRuntimeConfig: true } },
    api: apiClient,
    apiFetch: (p, init) => apiClient.apiFetch(p, init),
    t: (_k, params, fb) => {
      let s = String(fb || "");
      if (params) for (const [k, v] of Object.entries(params)) s = s.replaceAll("{" + k + "}", String(v));
      return s;
    },
    showToast: (key, params, kind, fb) => toasts.push({ key, params, kind, fb }),
    formatErrorDetail: (err) => String((err && err.message) || "Unknown error"),
    formatBytes: (n) => String(n || 0) + " B",
    formatTimestamp: (ts) => ts || "--",
    confirm: () => Promise.resolve(true),
    openAuthDialog: () => { authDialogOpened++; },
  };

  let navigatedOpts = null;
  const stagedRules = [];
  const autoInst = ctx.kakeraAutomation.create({
    kakera: fakeKakera,
    isActive: () => true,
    requestRender: () => { tree = autoInst.renderSection(); },
    navigateSection: (sec, opts) => { navigatedSection = sec; navigatedOpts = opts || null; },
    stageRelocateRule: (rule) => { stagedRules.push(rule); return true; },
    openTaskDetail: (id) => { openedTaskId = id; },
  });

  // Switch via keyboard ArrowRight from watch -> relocate!
  autoInst.onActivate(true);
  await flush();
  tree = autoInst.renderSection();
  const watchTabBtn = tree.find((n) => n.getAttribute("data-auto-tab") === "watch");
  assert.equal(watchTabBtn.getAttribute("role"), "tab");
  assert.equal(watchTabBtn.getAttribute("aria-selected"), "true");
  assert.equal(watchTabBtn.getAttribute("aria-controls"), "auto-panel-watch");
  watchTabBtn.dispatch("keydown", { key: "ArrowRight" });
  await flush();

  const relocTabBtn = tree.find((n) => n.getAttribute("data-auto-tab") === "relocate");
  assert.equal(relocTabBtn.getAttribute("aria-selected"), "true");
  assert.equal(relocTabBtn.getAttribute("aria-controls"), "auto-panel-relocate");
  const relocPanel = tree.find((n) => n.getAttribute("data-auto-panel") === "relocate");
  assert.ok(relocPanel);
  assert.equal(relocPanel.getAttribute("role"), "tabpanel");
  assert.equal(relocPanel.getAttribute("aria-labelledby"), "auto-tab-relocate");

  // Verify Summary + Config link + XSS safety (no IMG elements created!)
  const panelText = collectText(relocPanel);
  assert.ok(panelText.includes("Poll: 15s"), "missing poll_interval badge");
  assert.ok(panelText.includes("Debounce: 2s"), "missing event_debounce badge");
  assert.ok(panelText.includes("Settle: 5s"), "missing settle_delay badge");
  assert.ok(panelText.includes(xssPayload), "XSS payload must appear escaped as plain textContent");
  assert.equal(relocPanel.find((n) => n.tagName === "IMG" || n.tagName === "SCRIPT"), null, "XSS must never create DOM elements");

  const cfgBtn = relocPanel.find((n) => n.getAttribute("data-auto-relocate-open-config") === "true");
  cfgBtn.dispatch("click");
  assert.equal(navigatedSection, "cfg-automation");
  assert.equal(navigatedOpts && navigatedOpts.anchor, "relocate", "Configure Rules must pass anchor: relocate");

  // Trigger Dry-Run All and verify request + latest result card
  const dryRunAllBtn = relocPanel.find((n) => n.getAttribute("data-auto-relocate-dryrun-all") === "true");
  dryRunAllBtn.dispatch("click");
  await flush();
  const reconcileCall = fetchCalls.find((c) => c.url === "/kakera/api/v1/relocate/reconcile");
  assert.ok(reconcileCall);
  assert.deepEqual(JSON.parse(reconcileCall.init.body), { dry_run: true });
  assert.ok(tree.find((n) => n.getAttribute("data-auto-relocate-last-result") === "true"), "Latest Dry-Run result card must render");
  assert.ok(toasts.some((x) => x.key === "automation.relocateDryRunDone"));

  // Per-rule Run button sends rule_id
  const runRuleBtn = tree.find((n) => n.getAttribute("data-auto-relocate-rule-run") === "media-sync");
  runRuleBtn.dispatch("click");
  await flush();
  const perRuleCall = fetchCalls.filter((c) => c.url === "/kakera/api/v1/relocate/reconcile").slice(-1)[0];
  assert.deepEqual(JSON.parse(perRuleCall.init.body), { rule_id: "media-sync" });

  // Clicking per-rule Test button opens Rule Tester pre-selected with that rule_id
  const testRuleBtn = tree.find((n) => n.getAttribute("data-auto-relocate-rule-test") === "media-sync");
  testRuleBtn.dispatch("click");
  const ruleSelect = tree.find((n) => n.getAttribute("data-auto-relocate-test-rule") === "true");
  assert.ok(ruleSelect, "Rule Tester must open on clicking per-rule Test");
  assert.equal(ruleSelect.value, "media-sync");

  // 403 privileged-auth handling in Rule Tester
  nextTestResp = async () => ({
    status: 403,
    ok: false,
    text: async () => JSON.stringify({ code: "forbidden", message: "relocate rule testing requires authenticated caller" }),
  });
  tree.find((n) => n.getAttribute("data-auto-relocate-test-submit") === "true").dispatch("click");
  await flush();
  const errBox = tree.find((n) => n.getAttribute("data-auto-relocate-test-error") === "true");
  assert.ok(errBox && !errBox.classList.contains("hidden"));
  assert.ok(collectText(errBox).includes("server.secret"), "403 error must guide user to sign in with server.secret");
  const signInBtn = tree.find((n) => n.getAttribute("data-auto-relocate-signin") === "true");
  assert.ok(signInBtn, "403 error must expose Sign In button");
  signInBtn.dispatch("click");
  assert.equal(authDialogOpened, 1);

  // Switch to Draft Rule JSON + offline NDJSON sample_response + rich stage-by-stage trace render
  const modeSel = tree.find((n) => n.getAttribute("data-auto-relocate-test-mode") === "true");
  modeSel.value = "draft";
  modeSel.dispatch("change");
  const draftTa = tree.find((n) => n.getAttribute("data-auto-relocate-test-draft") === "true");
  assert.ok(draftTa && draftTa.value.includes("external-library-sync"), "switching to draft mode loads vendor-neutral example");
  const sampleTa = tree.find((n) => n.getAttribute("data-auto-relocate-test-sample") === "true");
  sampleTa.value = '{"destination":"/remote/isos/ubuntu.iso"}\n{"destination":"/remote/other/ubuntu.iso"}';
  sampleTa.dispatch("input");

  let capturedTestBody = null;
  nextTestResp = async (_url, init) => {
    capturedTestBody = JSON.parse(init.body);
    return {
      status: 200,
      ok: true,
      text: async () => JSON.stringify({
        rule_id: "external-library-sync",
        tasks: [
          {
            task_id: "00000000000000bb",
            task_name: "Ubuntu ISO " + xssPayload,
            from_dir: "/downloads/incoming",
            matched: true,
            match_reason: "matched prefix",
            source_ready: true,
            source_check: "any_missing",
            missing_files: ["ubuntu.iso"],
            locators: [
              {
                locator_index: 0,
                kind: "http_json",
                extracted: ["/remote/isos/ubuntu.iso"],
                mapped: ["/data/library/isos"],
                warnings: ["partial cache"],
                candidates: [
                  { dir: "/data/library/bad", verified: false, detail: "piece_hash_mismatch: piece 0" },
                  { dir: "/data/library/isos", verified: true, detail: "" },
                ],
                error: "",
              },
            ],
            decision: "would_relocate",
            verify_mode: "quick_hash",
            selected_dir: "/data/library/isos",
            detail: "",
          },
        ],
      }),
    };
  };
  tree.find((n) => n.getAttribute("data-auto-relocate-test-submit") === "true").dispatch("click");
  await flush();

  assert.equal(capturedTestBody.rule.id, "external-library-sync");
  assert.equal(typeof capturedTestBody.sample_response, "string");
  const traceEl = tree.find((n) => n.getAttribute("data-auto-relocate-trace-results") === "true");
  assert.ok(traceEl, "diagnostic trace must render");
  const traceText = collectText(traceEl);
  assert.ok(traceText.includes("matched prefix"));
  assert.ok(traceText.includes("ubuntu.iso"));
  assert.ok(traceText.includes("piece_hash_mismatch: piece 0"));
  assert.ok(traceText.includes("/data/library/isos"));
  assert.ok(traceText.includes("partial cache"));
  assert.ok(traceText.includes("quick_hash"));
  assert.ok(traceText.includes("would_relocate"));
  assert.equal(traceEl.find((n) => n.tagName === "IMG" || n.tagName === "SCRIPT"), null);

  // Commit 2B: preflight_warnings must render even when tasks is empty ([]), with XSS safety & locator_index handling.
  nextTestResp = async () => ({
    status: 200,
    ok: true,
    text: async () => JSON.stringify({
      rule_id: "external-library-sync",
      preflight_warnings: [
        { code: "size_verify_zero_settle", locator_index: -1, detail: "rule-level " + xssPayload },
        { code: "env_var_unset", locator_index: 0, detail: "missing KAKERA_RELOCATE_SECRET_API " + xssPayload },
      ],
      tasks: [],
    }),
  });
  tree.find((n) => n.getAttribute("data-auto-relocate-test-submit") === "true").dispatch("click");
  await flush();
  const pfBox = tree.find((n) => n.getAttribute("data-auto-relocate-preflight-warnings") === "true");
  assert.ok(pfBox, "preflight_warnings must render even when tasks is empty");
  const pfItems = pfBox.findAll((n) => n.getAttribute("data-auto-relocate-preflight-item") !== null);
  assert.equal(pfItems.length, 2);
  assert.equal(collectText(pfItems[0]).includes("locator #"), false, "locator_index -1 must not render locator badge");
  assert.equal(collectText(pfItems[0]).includes("rule-level " + xssPayload), true);
  assert.equal(collectText(pfItems[1]).includes("locator #0"), true, "locator_index >= 0 must render locator #0");
  assert.equal(pfBox.find((n) => n.tagName === "IMG" || n.tagName === "SCRIPT"), null, "preflight_warnings must be XSS-safe");

  // Commit 2B: openRelocateTester with redactedNotice + Draft "Add to Config Draft" validation & handoff.
  autoInst.openRelocateTester({
    mode: "draft",
    draftJson: '{"id":"custom-draft","match":{"source_prefixes":["/src"]},"locators":[{"type":"local_scan","roots":["/dst"]}]}',
    redactedNotice: true,
  });
  assert.ok(tree.find((n) => n.getAttribute("data-auto-relocate-redacted-hint") === "true"), "redactedNotice must show redacted hint");
  const stageBtn = tree.find((n) => n.getAttribute("data-auto-relocate-stage-draft") === "true");
  assert.ok(stageBtn, "Add to Config Draft button must render in draft mode");
  // Invalid JSON must show error and NOT call stageRelocateRule.
  const dTa = tree.find((n) => n.getAttribute("data-auto-relocate-test-draft") === "true");
  dTa.value = "{bad-json";
  dTa.dispatch("input");
  stageBtn.dispatch("click");
  assert.equal(stagedRules.length, 0, "invalid draft JSON must not call stageRelocateRule");
  assert.equal(tree.find((n) => n.getAttribute("data-auto-relocate-test-error") === "true").classList.contains("hidden"), false);
  // Valid JSON calls stageRelocateRule.
  dTa.value = '{"id":"custom-draft","match":{"source_prefixes":["/src"]},"locators":[{"type":"local_scan","roots":["/dst"]}]}';
  dTa.dispatch("input");
  stageBtn.dispatch("click");
  assert.equal(stagedRules.length, 1);
  assert.equal(stagedRules[0].id, "custom-draft");
  // Load Example clears redactedNotice.
  tree.find((n) => n.getAttribute("data-auto-relocate-load-example") === "true").dispatch("click");
  assert.equal(tree.find((n) => n.getAttribute("data-auto-relocate-redacted-hint") === "true"), null);

  // History filter + task link + pagination
  const taskBtn = tree.find((n) => n.getAttribute("data-auto-task-id") === "00000000000000aa");
  taskBtn.dispatch("click");
  assert.equal(openedTaskId, "00000000000000aa");

  const actionSel = tree.find((n) => n.getAttribute("data-auto-relocate-hist-action") === "true");
  actionSel.value = "ambiguous";
  actionSel.dispatch("change");
  await flush();
  const histCalls = fetchCalls.filter((c) => c.url.startsWith("/kakera/api/v1/relocate/history"));
  assert.ok(histCalls.some((c) => c.url.includes("action=ambiguous") && c.url.includes("limit=25") && c.url.includes("offset=0")));

  // Pagination Next button advances offset to 25
  const nextBtn = tree.find((n) => n.tagName === "BUTTON" && n.textContent === "Next");
  assert.ok(nextBtn && !nextBtn.disabled);
  nextBtn.dispatch("click");
  await flush();
  const histCallsAfterPage = fetchCalls.filter((c) => c.url.startsWith("/kakera/api/v1/relocate/history"));
  assert.ok(histCallsAfterPage.slice(-1)[0].url.includes("offset=25"));

  // Stale in-flight reconcile after session reset must not break state
  nextReconcileDeferred = makeDeferred();
  tree.find((n) => n.getAttribute("data-auto-relocate-reconcile-all") === "true").dispatch("click");
  autoInst.onSessionReset();
  nextReconcileDeferred.reject(new Error("stale"));
  await flush();
  nextReconcileDeferred = null;
}

async function testSettingsRelocateClosedLoop() {
  const root = new FakeEl("section");
  root.id = "view-settings";
  let scrolledSelectors = [];
  let activeEl = null;
  const toasts = [];
  const patchCalls = [];
  let deferredConfigGet = null;
  let snapHasSecret = true;

  const savedServerRules = [
    {
      id: "sync-http",
      match: { source_prefixes: ["/downloads/src"] },
      locators: [
        {
          type: "http_json",
          url: "https://api.example.local/v1/transfers",
          headers: { Authorization: "[REDACTED]" },
          extract_spec: { extract: [{ path: "dest" }] },
          path_maps: [{ from: "/remote", to: "/data/media" }],
        },
      ],
    },
  ];

  const makeSnap = () => ({
    has_secret: snapHasSecret,
    config_file: "/etc/kakera/kakera.yaml",
    values: {
      automation: {
        enabled: true,
        relocate: {
          enabled: true,
          rules: JSON.parse(JSON.stringify(savedServerRules)),
        },
      },
    },
    sources: {
      "automation.enabled": "yaml",
      "automation.relocate.enabled": "yaml",
      "automation.relocate.rules": "yaml",
    },
    schema: {
      version: 1,
      sections: ["automation"],
      fields: [
        { key: "automation.enabled", section: "automation", tier: "tier2", value_kind: "bool", default: false },
        { key: "automation.relocate.enabled", section: "automation", tier: "tier2", value_kind: "bool", default: false },
        { key: "automation.relocate.rules", section: "automation", tier: "tier2", value_kind: "json", has_secret: true, secret_kind: "composite", privileged: true, default: [] },
      ],
    },
    db_overrides: [],
    runtime_overrides: [],
    pending_fields: [],
  });

  function queryBySelector(node, sel) {
    const m = /^\[([a-z0-9-]+)="([^"]+)"\]$/.exec(sel);
    if (!m) return null;
    return node.find((n) => n.getAttribute(m[1]) === m[2]);
  }

  const busHandlers = new Map();
  const ctx = {
    console, Date, Math, URL, URLSearchParams, TextEncoder, TextDecoder,
    Number, String, Boolean, Array, Object, Error, Map, Set, Promise, JSON,
    encodeURIComponent, decodeURIComponent, isNaN, isFinite, setTimeout, clearTimeout,
    Element: FakeEl,
    document: {
      get activeElement() { return activeEl; },
      createElement: (tag) => {
        const el = new FakeEl(tag);
        el.focus = () => { activeEl = el; el.focused = true; };
        el.scrollIntoView = () => {
          scrolledSelectors.push(
            el.getAttribute("data-cfg-subgroup")
              ? "subgroup:" + el.getAttribute("data-cfg-subgroup")
              : el.getAttribute("data-cfg-relocate-rule-row") !== null
                ? "row:" + el.getAttribute("data-cfg-relocate-rule-row")
                : el.tagName
          );
        };
        return el;
      },
      createDocumentFragment: () => new FakeEl("fragment"),
      getElementById: (id) => root.find((n) => n.id === id),
      querySelector: (sel) => queryBySelector(root, sel),
    },
  };
  ctx.globalThis = ctx;
  ctx.window = ctx;
  ctx.kakera = {
    state: { locale: "en", capabilities: { apiV1: true, hasRuntimeConfig: true, hasConfigReload: false } },
    register: () => {},
    bus: {
      on: (ev, fn) => {
        if (!busHandlers.has(ev)) busHandlers.set(ev, []);
        busHandlers.get(ev).push(fn);
      },
      emit: (ev, payload) => {
        for (const fn of (busHandlers.get(ev) || []).slice()) fn(payload);
      },
    },
    apiFetch: async (url, init) => {
      const method = (init && init.method) || "GET";
      if (url === "/kakera/api/v1/config" && method === "GET") {
        if (deferredConfigGet) return deferredConfigGet.promise;
        return makeSnap();
      }
      if (url === "/kakera/api/v1/config" && method === "PATCH") {
        patchCalls.push(init.body);
        return { snapshot: makeSnap(), result: {} };
      }
      if (url === "/kakera/api/v1/relocate/status") {
        return { enabled: true, relocate_enabled: true, running: true, rules: [{ id: "sync-http", enabled: true }] };
      }
      if (url.startsWith("/kakera/api/v1/relocate/history")) {
        return { total: 0, limit: 25, offset: 0, items: [] };
      }
      if (url === "/kakera/api/v1/watch/status") {
        return { enabled: true, watch_enabled: false, dirs: [] };
      }
      if (url.startsWith("/kakera/api/v1/watch/history")) {
        return { total: 0, limit: 25, offset: 0, items: [] };
      }
      return {};
    },
    t: (_k, params, fb) => {
      let s = String(fb || "");
      if (params) for (const [k, v] of Object.entries(params)) s = s.replaceAll("{" + k + "}", String(v));
      return s;
    },
    showToast: (key, params, kind, fb) => toasts.push({ key, params, kind, fb }),
    formatErrorDetail: (e) => String((e && e.message) || ""),
    formatBytes: (n) => String(n || 0) + " B",
    formatTimestamp: (ts) => ts || "--",
    confirm: () => Promise.resolve(true),
  };

  for (const rel of [
    "js/config-validators.js",
    "js/config-widgets.js",
    "js/config-panel.js",
    "js/automation-relocate.js",
    "js/automation.js",
    "js/settings.js",
  ]) {
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
  }

  const S = ctx.kakeraSettings;
  S.mount(root, ctx.kakera);
  S.onActivate("cfg-automation");
  await flush();

  // 1. Clicking "Open Auto-Relocate Status" inside Auto-Relocate subgroup lands directly on relocate tab (not watch).
  const openRelStatusBtn = root.find((n) => n.getAttribute("data-cfg-action") === "open-relocate-status");
  assert.ok(openRelStatusBtn, "Auto-Relocate subgroup must expose Open Auto-Relocate Status button");
  openRelStatusBtn.dispatch("click");
  await flush();
  assert.equal(S.getActiveSection(), "automation");
  assert.ok(root.find((n) => n.getAttribute("data-auto-panel") === "relocate"), "must land directly on relocate subtab");

  // 2. Clicking "Configure Rules" scrolls to Auto-Relocate subgroup.
  scrolledSelectors = [];
  root.find((n) => n.getAttribute("data-auto-relocate-open-config") === "true").dispatch("click");
  await flush();
  assert.equal(S.getActiveSection(), "cfg-automation");
  assert.equal(scrolledSelectors.includes("subgroup:automation-relocate"), true, "Configure Rules must scroll to Auto-Relocate subgroup");

  // 3. Clicking rule card "Test" on unchanged saved rule opens Rule Tester in mode: "saved".
  root.find((n) => n.getAttribute("data-cfg-relocate-rule-test") === "0").dispatch("click");
  await flush();
  assert.equal(S.getActiveSection(), "automation");
  assert.equal(root.find((n) => n.getAttribute("data-auto-relocate-test-mode") === "true").value, "saved");
  assert.equal(root.find((n) => n.getAttribute("data-auto-relocate-test-rule") === "true").value, "sync-http");
  assert.equal(root.find((n) => n.getAttribute("data-auto-relocate-redacted-hint") === "true"), null);

  // 4. Modifying saved rule (with [REDACTED] header) and clicking "Test" opens mode: "draft" with redactedNotice.
  S.navigateSection("cfg-automation");
  await flush();
  const srcTa = root.find((n) => n.getAttribute("data-cfg-relocate-rule-source-prefixes") === "0");
  srcTa.value = "/downloads/changed";
  srcTa.dispatch("input");
  root.find((n) => n.getAttribute("data-cfg-relocate-rule-test") === "0").dispatch("click");
  await flush();
  assert.equal(root.find((n) => n.getAttribute("data-auto-relocate-test-mode") === "true").value, "draft");
  assert.ok(root.find((n) => n.getAttribute("data-auto-relocate-test-draft") === "true").value.includes("/downloads/changed"));
  assert.ok(root.find((n) => n.getAttribute("data-auto-relocate-redacted-hint") === "true"), "modified redacted rule must show redactedNotice");

  // 5. Clicking "Add to Config Draft" stages deduplicated rule into unsaved draft (0 PATCH!), scrolls & focuses new card.
  const draftIn = root.find((n) => n.getAttribute("data-auto-relocate-test-draft") === "true");
  draftIn.value = JSON.stringify({
    id: "sync-http",
    match: { source_prefixes: ["/downloads/tested"] },
    locators: [{ type: "local_scan", roots: ["/data/tested"] }],
    action: { dry_run: true },
  });
  draftIn.dispatch("input");
  scrolledSelectors = [];
  root.find((n) => n.getAttribute("data-auto-relocate-stage-draft") === "true").dispatch("click");
  await flush();
  assert.equal(S.getActiveSection(), "cfg-automation");
  assert.equal(patchCalls.length, 0, "staging from Rule Tester must NEVER auto-PATCH");
  assert.equal(root.findAll((n) => n.getAttribute("data-cfg-relocate-rule-row") !== null).length, 2);
  assert.equal(root.find((n) => n.getAttribute("data-cfg-relocate-rule-id") === "1").value, "sync-http-2");
  assert.equal(scrolledSelectors.includes("row:1"), true, "must scroll newly staged rule row into view");
  assert.equal(activeEl && activeEl.id, "cfg-rel-1-id", "must focus newly staged rule ID input");
  assert.ok(toasts.some((x) => x.key === "cfg.ui.relocateStagedToast" && x.params && x.params.id === "sync-http-2"));
  assert.ok(root.find((n) => n.getAttribute("data-cfg-action") === "save"), "Save Bar must appear with unsaved draft");

  // 6. Invalid Raw JSON guard: must refuse staging without clobbering user's broken Raw JSON.
  root.find((n) => n.getAttribute("data-cfg-relocate-mode") === "json").dispatch("click");
  const rawTa = root.find((n) => n.getAttribute("data-cfg-relocate-raw-json") !== null);
  rawTa.value = "[{broken-raw";
  rawTa.dispatch("input");
  S.navigateSection("automation", {
    tab: "relocate",
    tester: {
      mode: "draft",
      draftJson: '{"id":"blocked-by-raw","match":{"source_prefixes":["/a"]},"locators":[{"type":"local_scan","roots":["/b"]}]}',
    },
  });
  await flush();
  toasts.length = 0;
  root.find((n) => n.getAttribute("data-auto-relocate-stage-draft") === "true").dispatch("click");
  await flush();
  assert.ok(toasts.some((x) => x.key === "cfg.ui.relocateStageRawJsonInvalid"), "must warn on broken Raw JSON");
  assert.equal(root.find((n) => n.getAttribute("data-cfg-relocate-raw-json") !== null).value, "[{broken-raw", "broken Raw JSON must not be clobbered");

  // 7. Async snapshot queue: after session:reset (snapshot null), staging waits for GET /config then stages cleanly.
  ctx.kakera.bus.emit("session:reset", {});
  await flush();
  deferredConfigGet = makeDeferred();
  S.navigateSection("automation", {
    tab: "relocate",
    tester: {
      mode: "draft",
      draftJson: '{"id":"queued-rule","match":{"source_prefixes":["/q"]},"locators":[{"type":"local_scan","roots":["/qd"]}]}',
    },
  });
  await flush();
  toasts.length = 0;
  root.find((n) => n.getAttribute("data-auto-relocate-stage-draft") === "true").dispatch("click");
  await flush();
  // Still loading: rule not staged yet.
  assert.equal(toasts.some((x) => x.key === "cfg.ui.relocateStagedToast"), false);
  deferredConfigGet.resolve(makeSnap());
  deferredConfigGet = null;
  await flush();
  assert.equal(root.findAll((n) => n.getAttribute("data-cfg-relocate-rule-row") !== null).length, 2, "queued rule must stage once snapshot resolves");
  assert.equal(root.find((n) => n.getAttribute("data-cfg-relocate-rule-id") === "1").value, "queued-rule");

  // 8. session:reset clears pendingStagedRelocateRule so stale queued rule never leaks after reset.
  ctx.kakera.bus.emit("session:reset", {});
  await flush();
  deferredConfigGet = makeDeferred();
  S.navigateSection("automation", {
    tab: "relocate",
    tester: {
      mode: "draft",
      draftJson: '{"id":"stale-rule","match":{"source_prefixes":["/s"]},"locators":[{"type":"local_scan","roots":["/sd"]}]}',
    },
  });
  await flush();
  root.find((n) => n.getAttribute("data-auto-relocate-stage-draft") === "true").dispatch("click");
  ctx.kakera.bus.emit("session:reset", {});
  deferredConfigGet.resolve(makeSnap());
  deferredConfigGet = null;
  await flush();
  S.navigateSection("cfg-automation");
  await flush();
  assert.equal(root.findAll((n) => n.getAttribute("data-cfg-relocate-rule-row") !== null).length, 1, "stale queued rule must be cleared by session:reset");

  // 9. Privileged lock protection (has_secret: false): refuses staging with toast and 0 draft mutation.
  snapHasSecret = false;
  ctx.kakera.bus.emit("auth:changed", {});
  await flush();
  S.navigateSection("automation", {
    tab: "relocate",
    tester: {
      mode: "draft",
      draftJson: '{"id":"locked-rule","match":{"source_prefixes":["/l"]},"locators":[{"type":"local_scan","roots":["/ld"]}]}',
    },
  });
  await flush();
  toasts.length = 0;
  root.find((n) => n.getAttribute("data-auto-relocate-stage-draft") === "true").dispatch("click");
  await flush();
  assert.ok(toasts.some((x) => x.key === "cfg.ui.relocateStageLocked"), "privileged lock must block staging with warn toast");
  assert.equal(root.find((n) => n.getAttribute("data-cfg-action") === "save"), null, "locked staging must not create unsaved draft");

  // 10. Async queued staging rejected by privileged lock must NOT stay stuck on Loading and must still scroll to anchor.
  ctx.kakera.bus.emit("session:reset", {});
  await flush();
  deferredConfigGet = makeDeferred();
  S.navigateSection("automation", {
    tab: "relocate",
    tester: {
      mode: "draft",
      draftJson: '{"id":"async-locked-rule","match":{"source_prefixes":["/al"]},"locators":[{"type":"local_scan","roots":["/ald"]}]}',
    },
  });
  await flush();
  toasts.length = 0;
  scrolledSelectors = [];
  root.find((n) => n.getAttribute("data-auto-relocate-stage-draft") === "true").dispatch("click");
  await flush();
  assert.ok(root.find((n) => n.classList.contains("settings-loading")), "panel should show loading while snapshot is pending");
  deferredConfigGet.resolve(makeSnap());
  deferredConfigGet = null;
  await flush();
  assert.ok(toasts.some((x) => x.key === "cfg.ui.relocateStageLocked"), "async locked staging must emit relocateStageLocked toast");
  assert.equal(root.find((n) => n.classList.contains("settings-loading")), null, "panel must not stay stuck on Loading after rejected queued staging");
  assert.ok(root.find((n) => n.getAttribute("data-cfg-subgroup") === "automation-relocate"), "Auto-Relocate subgroup must render after rejected queued staging");
  assert.equal(scrolledSelectors.includes("subgroup:automation-relocate"), true, "must still scroll to Auto-Relocate anchor when queued staging is rejected");
  assert.equal(root.find((n) => n.getAttribute("data-cfg-action") === "save"), null, "rejected async staging must not create unsaved draft");
}

async function main() {
  await testApiClientRelocateMethods();
  await testStatusRelocateMetricsRender();
  await testRelocateSubtabEndToEnd();
  await testSettingsRelocateClosedLoop();
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`

const splitPaneAndScrollPreservationNodeHarness = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const assetsDir = process.argv[2];

function makeFakeEl(tag) {
  const attrs = new Map();
  const classSet = new Set();
  const node = {
    tagName: String(tag || "DIV").toUpperCase(),
    nodeType: 1,
    _connectedRoot: false,
    id: "",
    type: "",
    name: "",
    value: "",
    href: "",
    title: "",
    placeholder: "",
    autocomplete: "",
    spellcheck: false,
    rows: 0,
    step: "",
    checked: false,
    disabled: false,
    hidden: false,
    open: false,
    selected: false,
    scrollTop: 0,
    scrollLeft: 0,
    textContent: "",
    style: (() => {
      const props = new Map();
      return {
        setProperty(k, v) { props.set(String(k), String(v)); },
        getPropertyValue(k) { return props.has(String(k)) ? props.get(String(k)) : ""; },
        removeProperty(k) { const prev = props.get(String(k)) || ""; props.delete(String(k)); return prev; },
      };
    })(),
    children: [],
    parentNode: null,
    listeners: {},
    get isConnected() {
      let cur = node;
      while (cur) {
        if (cur._connectedRoot) return true;
        cur = cur.parentNode || null;
      }
      return false;
    },
    contains(other) {
      let cur = other;
      while (cur) {
        if (cur === node) return true;
        cur = cur.parentNode || null;
      }
      return false;
    },
    closest(selector) {
      const parts = String(selector || "").split(",").map((p) => p.trim()).filter(Boolean);
      let cur = node;
      while (cur) {
        for (const p of parts) {
          const attrM = p.match(/^\[([^=\]]+)="([^"]*)"\]$/);
          if (attrM && cur.getAttribute(attrM[1]) === attrM[2]) return cur;
          if (p.startsWith("#") && cur.id === p.slice(1)) return cur;
          if (p.startsWith(".") && cur.classList.contains(p.slice(1))) return cur;
          if (cur.tagName === p.toUpperCase()) return cur;
        }
        cur = cur.parentNode || null;
      }
      return null;
    },
    get className() { return Array.from(classSet).join(" "); },
    set className(v) {
      classSet.clear();
      for (const tok of String(v || "").split(/\s+/)) if (tok) classSet.add(tok);
    },
    classList: {
      add(...xs) { for (const x of xs) if (x) classSet.add(x); },
      remove(...xs) { for (const x of xs) if (x) classSet.delete(x); },
      toggle(x, force) {
        if (force === undefined) {
          if (classSet.has(x)) { classSet.delete(x); return false; }
          classSet.add(x);
          return true;
        }
        if (force) classSet.add(x); else classSet.delete(x);
        return Boolean(force);
      },
      contains(x) { return classSet.has(x); },
    },
    setAttribute(k, v) {
      attrs.set(k, String(v));
      if (k === "id") node.id = String(v);
      if (k === "class") node.className = String(v);
    },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    appendChild(ch) {
      if (!ch) return ch;
      if (ch.nodeType === 11 && Array.isArray(ch.children)) {
        for (const sub of ch.children.slice()) node.appendChild(sub);
        return ch;
      }
      if (ch.parentNode && ch.parentNode !== node && typeof ch.parentNode.removeChild === "function") {
        ch.parentNode.removeChild(ch);
      } else if (ch.parentNode === node) {
        const curIdx = node.children.indexOf(ch);
        if (curIdx >= 0) node.children.splice(curIdx, 1);
      }
      ch.parentNode = node;
      node.children.push(ch);
      return ch;
    },
    insertBefore(newChild, refChild) {
      if (!newChild) return newChild;
      if (newChild.nodeType === 11 && Array.isArray(newChild.children)) {
        for (const sub of newChild.children.slice()) node.insertBefore(sub, refChild);
        return newChild;
      }
      if (newChild.parentNode && typeof newChild.parentNode.removeChild === "function") {
        newChild.parentNode.removeChild(newChild);
      }
      newChild.parentNode = node;
      if (!refChild) {
        node.children.push(newChild);
        return newChild;
      }
      const idx = node.children.indexOf(refChild);
      if (idx < 0) node.children.push(newChild);
      else node.children.splice(idx, 0, newChild);
      return newChild;
    },
    append(...items) { for (const it of items) node.appendChild(it); },
    removeChild(ch) {
      const idx = node.children.indexOf(ch);
      if (idx >= 0) {
        node.children.splice(idx, 1);
        ch.parentNode = null;
      }
      return ch;
    },
    remove() {
      if (node.parentNode && typeof node.parentNode.removeChild === "function") {
        node.parentNode.removeChild(node);
      }
    },
    replaceChildren(...items) {
      for (const ch of node.children) ch.parentNode = null;
      node.children = [];
      for (const it of items) node.appendChild(it);
    },
    focus() {},
    addEventListener(ev, fn) {
      if (!node.listeners[ev]) node.listeners[ev] = [];
      node.listeners[ev].push(fn);
    },
    dispatch(ev, evtObj) {
      const list = (node.listeners[ev] || []).slice();
      const event = Object.assign({ preventDefault() {}, stopPropagation() {}, target: node }, evtObj || {});
      const results = [];
      for (const fn of list) results.push(fn(event));
      return Promise.all(results);
    },
    querySelector(sel) {
      if (sel.startsWith("#")) return findNode(node, (n) => n.id === sel.slice(1));
      if (sel.startsWith(".")) return findNode(node, (n) => n.classList.contains(sel.slice(1)));
      return findNode(node, (n) => n.tagName === sel.toUpperCase());
    },
    querySelectorAll(sel) {
      if (sel.startsWith(".")) return findAllNodes(node, (n) => n.classList.contains(sel.slice(1)));
      return findAllNodes(node, (n) => n.tagName === sel.toUpperCase());
    },
  };
  return node;
}

function makeFakeFragment() {
  return {
    nodeType: 11,
    children: [],
    appendChild(c) { if (c) this.children.push(c); return c; },
    append(...items) { for (const it of items) this.appendChild(it); },
  };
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

function findAllNodes(root, pred, out = []) {
  if (!root) return out;
  if (pred(root)) out.push(root);
  for (const ch of root.children || []) findAllNodes(ch, pred, out);
  return out;
}

function collectText(root) {
  if (!root) return "";
  let s = root.textContent ? String(root.textContent) : "";
  for (const ch of root.children || []) s += " " + collectText(ch);
  return s;
}

function makeDeferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

async function flush() {
  for (let i = 0; i < 10; i++) await Promise.resolve();
  await new Promise((r) => setTimeout(r, 15));
}

function formatTpl(tpl, params) {
  let out = String(tpl || "");
  if (params && typeof params === "object") {
    for (const [k, v] of Object.entries(params)) out = out.replaceAll("{" + k + "}", String(v));
  }
  return out;
}

// =========================================================================
// (a) detail.js: persistent shell, scrollTop discipline, scrollend/selection
//     deferral, Escape guards, #tasks-workspace.has-detail, detail:active
// =========================================================================
async function testDetailPersistentShellScrollAndGuards() {
  const workspace = makeFakeEl("div");
  workspace.id = "tasks-workspace";
  workspace._connectedRoot = true;
  const detailMount = makeFakeEl("div");
  detailMount.id = "detail-drawer-mount";
  workspace.appendChild(detailMount);

  const docListeners = new Map();
  const busListeners = new Map();
  const detailActiveEvents = [];
  const intervals = new Map();
  let nextIntervalId = 1;
  let openDialogNode = null;
  let selectionObj = { isCollapsed: true, rangeCount: 0, anchorNode: null, focusNode: null, toString: () => "" };
  let taskGetCount = 0;
  let nextGetDeferred = null;
  let deferAllTaskGets = false;
  const filesPatchBodies = [];

  const tasksById = new Map();
  const taskA = {
    id: "00000000000000a1",
    name: "TaskA-Initial",
    protocol: "bt",
    state: "active",
    dir: "/downloads/a",
    uris: ["https://example.com/a.bin"],
    files: [
      { index: 0, path: "file0.bin", length: 1000, completed_length: 250, selected: true, priority: 0 },
      { index: 1, path: "file1.bin", length: 1000, completed_length: 0, selected: true, priority: 0 },
    ],
    progress: { total_length: 2000, completed_length: 250, uploaded_length: 0 },
    metrics: { download_speed: 1024, upload_speed: 0, connections: 2, num_seeders: 1, verified_length: 0 },
  };
  const taskB = {
    id: "00000000000000b2",
    name: "TaskB-Active",
    protocol: "bt",
    state: "active",
    dir: "/downloads/b",
    uris: ["https://example.com/b.bin"],
    files: [{ index: 0, path: "b.bin", length: 4000, completed_length: 1000, selected: true, priority: 0 }],
    progress: { total_length: 4000, completed_length: 1000, uploaded_length: 0 },
    metrics: { download_speed: 2048, upload_speed: 0, connections: 3, num_seeders: 2, verified_length: 0 },
  };
  tasksById.set(taskA.id, taskA);
  tasksById.set(taskB.id, taskB);

  const optionsById = new Map([
    [taskA.id, { effective: { split: 8, max_download_limit: "0" }, overrides: { split: 8 } }],
    [taskB.id, { effective: { split: 4 }, overrides: {} }],
  ]);

  const registered = new Map();
  const t = (key, params, fb) => formatTpl(fb !== undefined ? fb : key, params);

  const ctx = {
    console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    URL, URLSearchParams, encodeURIComponent, decodeURIComponent, TextEncoder, TextDecoder,
    onscrollend: null,
    setTimeout,
    clearTimeout,
    setInterval(fn) {
      const id = nextIntervalId++;
      intervals.set(id, fn);
      return id;
    },
    clearInterval(id) { intervals.delete(id); },
    document: {
      hidden: false,
      activeElement: null,
      createElement: makeFakeEl,
      createDocumentFragment: makeFakeFragment,
      getElementById(id) {
        if (id === "tasks-workspace") return workspace;
        if (id === "detail-drawer-mount") return detailMount;
        return null;
      },
      querySelector(sel) {
        if (sel === "dialog[open]") return openDialogNode;
        return null;
      },
      getSelection: () => selectionObj,
      addEventListener(ev, fn) {
        if (!docListeners.has(ev)) docListeners.set(ev, []);
        docListeners.get(ev).push(fn);
      },
    },
    kakera: {
      t,
      i18nKey: (k) => k,
      renderMessage: (d) => (typeof d === "string" ? d : t(d.key || "", d.params || null, d.fallback !== undefined ? d.fallback : d.key)),
      formatBytes: (n) => String(n || 0) + " B",
      formatSpeed: (n) => String(n || 0) + " B/s",
      formatETA: () => "--",
      formatTimestamp: (v) => String(v || "--"),
      formatProtocol: (p) => String(p || "bt").toUpperCase(),
      normalizeProtocol: (p) => String(p || "bt"),
      formatState: (s) => String(s || "active"),
      formatErrorKind: (k) => String(k || ""),
      formatErrorDetail: (e) => String((e && e.message) || e || ""),
      deriveTaskName: (tk) => tk.name || tk.id,
      showToast() {},
      showError() {},
      toast() {},
      refreshAll: () => Promise.resolve(true),
      register: (name, mod) => registered.set(name, mod),
      state: { locale: "en", tasksById, capabilities: { apiV1: true, hasBT: true, hasTrackers: true } },
      bus: {
        on(ev, fn) {
          if (!busListeners.has(ev)) busListeners.set(ev, []);
          busListeners.get(ev).push(fn);
          return () => {};
        },
        emit(ev, payload) {
          if (ev === "detail:active") detailActiveEvents.push(payload);
          for (const fn of busListeners.get(ev) || []) fn(payload);
        },
      },
      apiFetch: async (url, init) => {
        const method = String((init && init.method) || "GET").toUpperCase();
        if (method === "PATCH" && url.endsWith("/files")) {
          filesPatchBodies.push(init && init.body ? JSON.parse(JSON.stringify(init.body)) : null);
          const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/files".length));
          const cur = tasksById.get(id);
          const patched = Object.assign({}, cur, {
            files: (cur.files || []).map((f) => {
              const hit = (init.body.files || []).find((pf) => pf.index === f.index);
              return hit ? Object.assign({}, f, { selected: Boolean(hit.selected) }) : f;
            }),
          });
          tasksById.set(id, patched);
          return patched;
        }
        if (url.endsWith("/options")) {
          const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length, -"/options".length));
          return optionsById.get(id) || { effective: {}, overrides: {} };
        }
        if (url.startsWith("/kakera/api/v1/tasks/")) {
          taskGetCount++;
          const id = decodeURIComponent(url.slice("/kakera/api/v1/tasks/".length));
          if (nextGetDeferred) {
            const d = nextGetDeferred;
            nextGetDeferred = null;
            return d.promise;
          }
          if (deferAllTaskGets) {
            return new Promise(() => {});
          }
          return tasksById.get(id);
        }
        return {};
      },
    },
  };
  ctx.globalThis = ctx;
  ctx.window = ctx;

  for (const rel of ["js/config-validators.js", "js/task-options.js", "js/detail.js"]) {
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
  }

  const detailMod = registered.get("detail");
  detailMod.mount();

  // Open Task A: verify #tasks-workspace.has-detail and detail:active event.
  detailMod.open(taskA.id);
  await flush();
  assert.equal(workspace.classList.contains("has-detail"), true, "#tasks-workspace must gain .has-detail on open");
  assert.equal(detailActiveEvents.slice(-1)[0].id, taskA.id, "detail:active must emit taskA id on open");

  const rootRef = detailMount.querySelector(".detail-root");
  const drawerRef = detailMount.querySelector(".detail-drawer");
  const bodyRef = detailMount.querySelector(".detail-body");
  const tabsBarRef = detailMount.querySelector(".detail-tabs");
  assert.ok(rootRef && drawerRef && bodyRef && tabsBarRef, "expected persistent shell nodes");

  const assertShellIdentity = (phase) => {
    assert.equal(detailMount.querySelector(".detail-root"), rootRef, phase + ": .detail-root must keep identity");
    assert.equal(detailMount.querySelector(".detail-drawer"), drawerRef, phase + ": .detail-drawer must keep identity");
    assert.equal(detailMount.querySelector(".detail-body"), bodyRef, phase + ": .detail-body must keep identity");
  };

  // Scroll down on Overview; verify 2s poll preserves shell & scrollTop.
  bodyRef.scrollTop = 240;
  tasksById.set(taskA.id, Object.assign({}, taskA, { name: "TaskA-Polled" }));
  for (const fn of intervals.values()) fn();
  await flush();
  assertShellIdentity("2s poll");
  assert.equal(bodyRef.scrollTop, 240, "2s poll must preserve bodyEl.scrollTop");
  assert.ok(collectText(drawerRef).includes("TaskA-Polled"), "2s poll must patch updated title in-place");

  // Manual Refresh click: stays on loaded content (no Loading flash) and preserves shell & scrollTop.
  const manualRefreshDef = makeDeferred();
  nextGetDeferred = manualRefreshDef;
  const refreshBtn = findNode(drawerRef, (n) => n.tagName === "BUTTON" && n.textContent === "Refresh");
  assert.ok(refreshBtn, "expected Detail Refresh button");
  refreshBtn.dispatch("click");
  await flush();
  assert.equal(refreshBtn.disabled, true, "manual Refresh must disable refresh button while in-flight");
  assert.equal(findNode(bodyRef, (n) => n.classList.contains("empty-state")), null, "manual Refresh on loaded task must NOT collapse body to Loading placeholder");
  assertShellIdentity("manual Refresh in-flight");
  assert.equal(bodyRef.scrollTop, 240, "manual Refresh in-flight must preserve bodyEl.scrollTop");
  manualRefreshDef.resolve(Object.assign({}, taskA, { name: "TaskA-Refreshed" }));
  await flush();
  assert.equal(refreshBtn.disabled, false, "manual Refresh must re-enable refresh button after resolve");
  assertShellIdentity("manual Refresh settled");
  assert.equal(bodyRef.scrollTop, 240, "manual Refresh must preserve bodyEl.scrollTop");
  assert.ok(collectText(drawerRef).includes("TaskA-Refreshed"));

  // SSE task:progress preserves shell & scrollTop and patches live metrics.
  ctx.kakera.bus.emit("task:progress", {
    task_id: taskA.id,
    progress: { total_length: 2000, completed_length: 1200, uploaded_length: 0 },
    metrics: { download_speed: 8192, upload_speed: 0, connections: 4, num_seeders: 2 },
  });
  assertShellIdentity("SSE task:progress");
  assert.equal(bodyRef.scrollTop, 240, "SSE task:progress must preserve bodyEl.scrollTop");
  assert.ok(collectText(bodyRef).includes("8192 B/s"), "SSE task:progress must patch Overview download speed in-place");

  // onLocaleChange() preserves shell, bodyEl.scrollTop, and tabsBarEl.scrollLeft.
  tabsBarRef.scrollLeft = 75;
  ctx.kakera.state.locale = "zh-CN";
  detailMod.onLocaleChange();
  assertShellIdentity("onLocaleChange");
  assert.equal(bodyRef.scrollTop, 240, "onLocaleChange() must preserve bodyEl.scrollTop");
  assert.equal(tabsBarRef.scrollLeft, 75, "onLocaleChange() must preserve tabsBarEl.scrollLeft");

  // Tab switch -> Files: resets bodyEl.scrollTop to 0 while keeping persistent shell.
  findNode(tabsBarRef, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
  await flush();
  assertShellIdentity("tab switch to files");
  assert.equal(bodyRef.scrollTop, 0, "tab switch must reset bodyEl.scrollTop to 0");

  // Files checkbox click preserves shell & scrollTop.
  bodyRef.scrollTop = 185;
  const fileCbs = findAllNodes(bodyRef, (n) => n.tagName === "INPUT" && n.type === "checkbox");
  assert.equal(fileCbs.length, 2, "expected 2 file checkboxes");
  fileCbs[1].checked = false;
  await fileCbs[1].dispatch("change");
  assertShellIdentity("files checkbox click");
  assert.equal(bodyRef.scrollTop, 185, "Files checkbox click must preserve bodyEl.scrollTop");
  assert.ok(collectText(bodyRef).includes("select_file: 0"), "Files checkbox toggle must update select_file preview");

  // Tab switch -> Options: resets scrollTop to 0; Reset/Keep button preserves shell & scrollTop.
  findNode(tabsBarRef, (n) => n.getAttribute("data-detail-tab") === "options").dispatch("click");
  await flush();
  assertShellIdentity("tab switch to options");
  assert.equal(bodyRef.scrollTop, 0, "tab switch to options must reset bodyEl.scrollTop to 0");

  bodyRef.scrollTop = 215;
  const resetBtn = findNode(bodyRef, (n) => n.tagName === "BUTTON" && n.textContent === "Reset");
  assert.ok(resetBtn, "expected Reset button for overridden split option");
  await resetBtn.dispatch("click");
  assertShellIdentity("options Reset click");
  assert.equal(bodyRef.scrollTop, 215, "Options Reset click must preserve bodyEl.scrollTop");
  assert.equal(resetBtn.textContent, "Keep", "Options Reset button must toggle to Keep");

  await resetBtn.dispatch("click");
  assertShellIdentity("options Keep click");
  assert.equal(bodyRef.scrollTop, 215, "Options Keep click must preserve bodyEl.scrollTop");
  assert.equal(resetBtn.textContent, "Reset", "Options Keep button must toggle back to Reset");

  // Task switch -> Task B: resets scrollTop to 0, emits detail:active, keeps persistent shell.
  detailMod.open(taskB.id);
  await flush();
  assertShellIdentity("task switch to Task B");
  assert.equal(bodyRef.scrollTop, 0, "task switch must reset bodyEl.scrollTop to 0");
  assert.equal(detailActiveEvents.slice(-1)[0].id, taskB.id, "detail:active must emit taskB id on task switch");

  // scroll -> scrollend deferral for BOTH handleLiveTaskProgress & passive poll.
  bodyRef.dispatch("scroll");
  const getsWhileScrollingBefore = taskGetCount;
  for (const fn of intervals.values()) fn();
  await flush();
  assert.equal(taskGetCount, getsWhileScrollingBefore, "passive 2s poll must defer while bodyScrolling");

  ctx.kakera.bus.emit("task:progress", {
    task_id: taskB.id,
    progress: { total_length: 4000, completed_length: 3000, uploaded_length: 0 },
    metrics: { download_speed: 65536, upload_speed: 0, connections: 5, num_seeders: 3 },
  });
  assert.equal(collectText(bodyRef).includes("65536 B/s"), false, "handleLiveTaskProgress must defer DOM mutation while scrolling");

  bodyRef.dispatch("scrollend");
  assert.equal(collectText(bodyRef).includes("65536 B/s"), true, "scrollend must flush deferred live progress into DOM");

  // Selection deferral for BOTH handleLiveTaskProgress & passive poll + selectionchange flush.
  const innerEl = bodyRef.children[0];
  selectionObj = {
    isCollapsed: false,
    rangeCount: 1,
    anchorNode: innerEl,
    focusNode: innerEl,
    toString: () => "TaskB-Active",
  };
  const getsWhileSelectedBefore = taskGetCount;
  for (const fn of intervals.values()) fn();
  await flush();
  assert.equal(taskGetCount, getsWhileSelectedBefore, "passive 2s poll must defer while text is selected in drawer");

  ctx.kakera.bus.emit("task:progress", {
    task_id: taskB.id,
    progress: { total_length: 4000, completed_length: 3500, uploaded_length: 0 },
    metrics: { download_speed: 99999, upload_speed: 0, connections: 6, num_seeders: 3 },
  });
  assert.equal(collectText(bodyRef).includes("99999 B/s"), false, "handleLiveTaskProgress must defer DOM mutation while drawer text is selected");

  selectionObj = { isCollapsed: true, rangeCount: 0, anchorNode: null, focusNode: null, toString: () => "" };
  for (const fn of docListeners.get("selectionchange") || []) fn({});
  assert.equal(collectText(bodyRef).includes("99999 B/s"), true, "selectionchange collapse must flush deferred live progress");

  // Escape key guards: ignored when defaultPrevented or dialog[open], closes otherwise.
  const dispatchDocKeydown = (ev) => {
    for (const fn of docListeners.get("keydown") || []) fn(ev);
  };
  dispatchDocKeydown({ key: "Escape", defaultPrevented: true });
  assert.equal(workspace.classList.contains("has-detail"), true, "Escape with defaultPrevented must NOT close drawer");
  assert.equal(detailMount.children.length, 1, "Escape with defaultPrevented must keep shell mounted");

  openDialogNode = makeFakeEl("dialog");
  openDialogNode.open = true;
  dispatchDocKeydown({ key: "Escape", defaultPrevented: false });
  assert.equal(workspace.classList.contains("has-detail"), true, "Escape while dialog[open] exists must NOT close drawer");
  assert.equal(detailMount.children.length, 1, "Escape while dialog[open] exists must keep shell mounted");

  openDialogNode = null;
  dispatchDocKeydown({ key: "Escape", defaultPrevented: false });
  assert.equal(workspace.classList.contains("has-detail"), false, "Escape with no modal dialog must clear #tasks-workspace.has-detail");
  assert.equal(detailMount.children.length, 0, "Escape close must tear down detail shell");
  assert.equal(detailActiveEvents.slice(-1)[0].id, "", "close must emit detail:active with empty id");

  // Pre-GET Files tab regression (SWR instant open before GET /tasks/:id resolves):
  // toggling 1 checkbox or clicking Invert + Apply must preserve untouched files' selected state.
  {
    const taskPreGet = {
      id: "00000000000000c3",
      name: "PreGetFilesTask",
      protocol: "bt",
      state: "paused",
      dir: "/downloads/c",
      files: [
        { index: 0, path: "docs/readme.txt", length: 1000, completed_length: 0, selected: true, priority: 0 },
        { index: 1, path: "media/skip.bin", length: 2000, completed_length: 0, selected: true, priority: 0 },
        { index: 2, path: "media/keep.bin", length: 3000, completed_length: 0, selected: true, priority: 0 },
      ],
      progress: { total_length: 6000, completed_length: 0, uploaded_length: 0 },
      metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0, verified_length: 0 },
    };
    const taskPreGetInvert = {
      id: "00000000000000c4",
      name: "PreGetInvertTask",
      protocol: "bt",
      state: "paused",
      dir: "/downloads/d",
      files: [
        { index: 0, path: "a.bin", length: 1000, completed_length: 0, selected: true, priority: 0 },
        { index: 1, path: "b.bin", length: 1000, completed_length: 0, selected: false, priority: 0 },
        { index: 2, path: "c.bin", length: 1000, completed_length: 0, selected: true, priority: 0 },
      ],
      progress: { total_length: 3000, completed_length: 0, uploaded_length: 0 },
      metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0, verified_length: 0 },
    };
    tasksById.set(taskPreGet.id, taskPreGet);
    tasksById.set(taskPreGetInvert.id, taskPreGetInvert);

    deferAllTaskGets = true;
    filesPatchBodies.length = 0;

    // 1) Toggle 1 file + Apply while GET /tasks/:id is still pending.
    detailMod.open(taskPreGet.id);
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
    const cbs1 = findAllNodes(detailMount, (n) => n.tagName === "INPUT" && n.type === "checkbox");
    assert.deepEqual(cbs1.map((c) => c.checked), [true, true, true], "pre-GET files checkboxes must seed from cached task.files");
    cbs1[1].checked = false;
    await cbs1[1].dispatch("change");
    assert.ok(collectText(detailMount).includes("select_file: 0,2"));
    const applyBtn1 = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Apply File Selection");
    assert.ok(applyBtn1 && !applyBtn1.disabled);
    await applyBtn1.dispatch("click");
    await flush();
    assert.equal(filesPatchBodies.length, 1, "pre-GET Apply must submit PATCH /files");
    assert.deepEqual(
      filesPatchBodies[0].files,
      [
        { index: 0, selected: true },
        { index: 1, selected: false },
        { index: 2, selected: true },
      ],
      "pre-GET Apply must preserve untouched files as selected:true instead of false"
    );

    // 2) Invert + Apply while GET /tasks/:id is still pending.
    detailMod.open(taskPreGetInvert.id);
    findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "files").dispatch("click");
    const invertBtn = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Invert");
    assert.ok(invertBtn, "expected Invert button");
    await invertBtn.dispatch("click");
    const cbs2 = findAllNodes(detailMount, (n) => n.tagName === "INPUT" && n.type === "checkbox");
    assert.deepEqual(cbs2.map((c) => c.checked), [false, true, false], "pre-GET Invert must invert cached task.files selection");
    const applyBtn2 = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Apply File Selection");
    await applyBtn2.dispatch("click");
    await flush();
    assert.equal(filesPatchBodies.length, 2, "pre-GET Invert+Apply must submit PATCH /files");
    assert.deepEqual(
      filesPatchBodies[1].files,
      [
        { index: 0, selected: false },
        { index: 1, selected: true },
        { index: 2, selected: false },
      ],
      "pre-GET Invert+Apply must send accurately inverted file selections"
    );

    deferAllTaskGets = false;
    detailMod.close();
  }
}

// =========================================================================
// (b) app.js + tasks.js: global_stat_updated skips .task-card rebuild,
//     refreshAll preserves .task-card identity in-place, detail:active class
// =========================================================================
async function testAppAndTasksScrollPreservation() {
  const byId = new Map();
  const registerEl = (id, tag) => {
    const el = makeFakeEl(tag || "div");
    el.id = id;
    el._connectedRoot = true;
    byId.set(id, el);
    return el;
  };

  for (const id of [
    "version-badge", "transport-pill", "api-secret", "btn-save-secret", "btn-add-open",
    "btn-refresh", "btn-poll", "btn-theme", "locale-select", "alert-banner",
    "stat-dl-speed", "stat-ul-speed", "stat-dl-limit", "stat-ul-limit",
    "stat-active", "stat-waiting", "stat-stopped", "stat-connections",
    "api-endpoint-label", "features-label", "last-updated",
    "confirm-dialog-mount", "auth-dialog-mount", "toast-container",
    "view-tasks", "view-settings", "view-status", "nav-tasks", "nav-settings", "nav-status",
    "tasks-mount",
  ]) {
    registerEl(id, id === "api-secret" ? "input" : id === "locale-select" ? "select" : "div");
  }

  let articleCreations = 0;
  let capturedSseOpts = null;
  const docListeners = new Map();
  let currentTasksPayload = [
    {
      id: "t1",
      name: "Alpha.iso",
      protocol: "http",
      state: "active",
      dir: "/downloads",
      progress: { total_length: 1000, completed_length: 200, uploaded_length: 0 },
      metrics: { download_speed: 500, upload_speed: 0, connections: 2, num_seeders: 0 },
    },
    {
      id: "t2",
      name: "Beta.iso",
      protocol: "bt",
      state: "paused",
      dir: "/downloads",
      progress: { total_length: 2000, completed_length: 1000, uploaded_length: 0 },
      metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 1 },
    },
  ];
  let currentStatsPayload = {
    download_speed: 500,
    upload_speed: 0,
    effective_download_limit: 0,
    effective_upload_limit: 0,
    num_active: 1,
    num_waiting: 1,
    num_stopped: 0,
    num_stopped_total: 0,
  };

  const ctx = {
    console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    URL, URLSearchParams, encodeURIComponent, decodeURIComponent, TextEncoder, TextDecoder,
    setTimeout,
    clearTimeout,
    setInterval: () => 1,
    clearInterval: () => {},
    addEventListener() {},
    document: {
      readyState: "loading",
      hidden: false,
      activeElement: null,
      documentElement: makeFakeEl("html"),
      createElement(tag) {
        if (String(tag || "").toLowerCase() === "article") articleCreations++;
        return makeFakeEl(tag);
      },
      createDocumentFragment: makeFakeFragment,
      getElementById: (id) => byId.get(id) || null,
      querySelectorAll: () => [],
      addEventListener(ev, fn) {
        if (!docListeners.has(ev)) docListeners.set(ev, []);
        docListeners.get(ev).push(fn);
      },
    },
    fetch: async (url) => {
      if (url === "/kakera/api/v1/health") {
        return { status: 200, ok: true, text: async () => JSON.stringify({ status: "ok" }) };
      }
      if (url === "/kakera/api/v1/version") {
        return {
          status: 200,
          ok: true,
          text: async () => JSON.stringify({ version: "1.0.0", protocols: ["http", "bt"], features: ["sse", "metrics"] }),
        };
      }
      if (url === "/kakera/api/v1/stats") {
        return { status: 200, ok: true, text: async () => JSON.stringify(currentStatsPayload) };
      }
      if (url.startsWith("/kakera/api/v1/tasks")) {
        return {
          status: 200,
          ok: true,
          text: async () => JSON.stringify({ items: currentTasksPayload, total: currentTasksPayload.length }),
        };
      }
      return { status: 200, ok: true, text: async () => "{}" };
    },
    kakeraSseClient: {
      create(opts) {
        capturedSseOpts = opts;
        return {
          connect() { if (opts.onStateChange) opts.onStateChange("connected", { reconnects: 0, droppedTotal: 0 }); },
          disconnect() {},
          reconnectNow() {},
          getStats: () => ({ reconnects: 0, droppedTotal: 0, lastEventAt: Date.now(), lastEventType: "global_stat_updated" }),
        };
      },
    },
  };
  ctx.globalThis = ctx;
  ctx.window = ctx;

  for (const rel of ["js/api-client.js", "app.js", "js/tasks.js"]) {
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
  }

  const seenMetas = [];
  ctx.kakera.register("meta-spy", {
    onStateChange(_st, meta) { seenMetas.push(meta && meta.kind); },
  });

  // Boot app.js via DOMContentLoaded.
  for (const fn of docListeners.get("DOMContentLoaded") || []) fn();
  await flush();

  const tasksMount = byId.get("tasks-mount");
  const taskList = findNode(tasksMount, (n) => n.id === "task-list");
  assert.ok(taskList && taskList.children.length === 2, "expected 2 rendered task cards");
  const card1 = taskList.children[0];
  const card2 = taskList.children[1];
  assert.equal(card1.getAttribute("data-task-id"), "t1");
  assert.equal(card2.getAttribute("data-task-id"), "t2");

  // 1) global_stat_updated -> meta.kind === "stats" skips .task-card rebuild.
  const articlesBeforeStats = articleCreations;
  seenMetas.length = 0;
  capturedSseOpts.onEvent("global_stat_updated", {
    stat: {
      download_speed: 4096,
      upload_speed: 1024,
      effective_download_limit: 0,
      effective_upload_limit: 0,
      num_active: 1,
      num_waiting: 1,
      num_stopped: 0,
      num_stopped_total: 0,
    },
  });
  assert.deepEqual(seenMetas, ["stats"], "global_stat_updated must notify modules with meta.kind === 'stats'");
  assert.equal(articleCreations, articlesBeforeStats, "global_stat_updated must NOT create any new .task-card elements");
  assert.equal(taskList.children[0], card1, "global_stat_updated must preserve card1 DOM identity");
  assert.equal(taskList.children[1], card2, "global_stat_updated must preserve card2 DOM identity");
  assert.equal(byId.get("stat-dl-speed").textContent, "4.00 KiB/s", "global_stat_updated must update topbar speed");

  // 2) refreshAll with unchanged order preserves exact .task-card DOM identity and patches in-place.
  currentTasksPayload = [
    {
      id: "t1",
      name: "Alpha-Renamed.iso",
      protocol: "http",
      state: "active",
      dir: "/downloads",
      progress: { total_length: 1000, completed_length: 600, uploaded_length: 0 },
      metrics: { download_speed: 2048, upload_speed: 0, connections: 4, num_seeders: 0 },
    },
    currentTasksPayload[1],
  ];
  const articlesBeforeRefresh = articleCreations;
  await ctx.kakera.refreshAll(false);
  await flush();
  assert.equal(articleCreations, articlesBeforeRefresh, "refreshAll with unchanged order must NOT create new .task-card elements");
  assert.equal(taskList.children[0], card1, "refreshAll must preserve card1 DOM identity");
  assert.equal(taskList.children[1], card2, "refreshAll must preserve card2 DOM identity");
  assert.equal(card1.querySelector(".task-name-btn").textContent, "Alpha-Renamed.iso", "refreshAll must patch task name in-place");
  assert.equal(card1.querySelector(".task-progress-pct").textContent, "60.0%", "refreshAll must patch progress pct in-place");

  // 3) detail:active toggles .task-card--inspected cleanly.
  ctx.kakera.bus.emit("detail:active", { id: "t1" });
  assert.equal(card1.classList.contains("task-card--inspected"), true, "detail:active(t1) must add .task-card--inspected to card1");
  assert.equal(card2.classList.contains("task-card--inspected"), false, "detail:active(t1) must leave card2 uninspected");

  ctx.kakera.bus.emit("detail:active", { id: "t2" });
  assert.equal(card1.classList.contains("task-card--inspected"), false, "detail:active(t2) must clear .task-card--inspected from card1");
  assert.equal(card2.classList.contains("task-card--inspected"), true, "detail:active(t2) must add .task-card--inspected to card2");

  ctx.kakera.bus.emit("detail:active", { id: "" });
  assert.equal(card1.classList.contains("task-card--inspected"), false);
  assert.equal(card2.classList.contains("task-card--inspected"), false);
}

// =========================================================================
// (c) settings.js + status.js + SWR sub-panels (bt-bans, cookies, taxonomy, automation)
// =========================================================================
async function testSettingsStatusAndSWRSubPanels() {
  // --- c1. settings.js: meta.kind === "stats" preserves .settings-nav nodes & scrollTop ---
  {
    const root = makeFakeEl("div");
    root.id = "view-settings";
    root._connectedRoot = true;
    const registered = new Map();
    let cfgStateChangeCalls = 0;

    const ctx = {
      console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
      document: {
        createElement: makeFakeEl,
        createDocumentFragment: makeFakeFragment,
        getElementById: (id) => (id === "view-settings" ? root : null),
      },
      kakeraConfigPanel: {
        create() {
          const secs = [
            { id: "cfg-download", title: "Download" },
            { id: "cfg-proxy", title: "Proxy" },
          ];
          return {
            isSectionId: (id) => secs.some((s) => s.id === id),
            getSections: () => secs,
            ensureLoaded() {},
            getDirtyCount: (id) => (id === "cfg-download" ? 1 : 0),
            renderSection: (id) => {
              const s = makeFakeEl("section");
              s.className = "settings-section";
              s.textContent = "Section " + id;
              return s;
            },
            renderSaveBar(el) { el.classList.add("hidden"); },
            onStateChange() { cfgStateChangeCalls++; },
          };
        },
      },
      kakera: {
        t: (_k, p, fb) => formatTpl(fb || _k, p),
        state: { locale: "en", capabilities: { apiV1: true, hasRuntimeConfig: true } },
        bus: { on: () => () => {}, emit() {} },
        register: (name, mod) => registered.set(name, mod),
      },
    };
    ctx.globalThis = ctx;
    ctx.window = ctx;

    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "settings.js"), "utf8"), ctx, { filename: "js/settings.js" });
    const settingsMod = registered.get("settings");
    settingsMod.mount(root, ctx.kakera);
    settingsMod.onViewActivate("settings", "cfg-download");

    const navEl = root.querySelector(".settings-nav");
    const dlNavBtn = findNode(navEl, (n) => n.getAttribute("data-settings-section") === "cfg-download");
    const proxyNavBtn = findNode(navEl, (n) => n.getAttribute("data-settings-section") === "cfg-proxy");
    assert.ok(navEl && dlNavBtn && proxyNavBtn, "expected settings nav buttons");

    navEl.scrollTop = 145;
    settingsMod.onStateChange(ctx.kakera.state, { kind: "stats" });
    assert.equal(cfgStateChangeCalls, 0, "settings.js must ignore meta.kind === 'stats' without notifying configPanel");
    assert.equal(findNode(navEl, (n) => n.getAttribute("data-settings-section") === "cfg-download"), dlNavBtn, "settings-nav Download button must preserve identity on stats");
    assert.equal(findNode(navEl, (n) => n.getAttribute("data-settings-section") === "cfg-proxy"), proxyNavBtn, "settings-nav Proxy button must preserve identity on stats");
    assert.equal(navEl.scrollTop, 145, "settings-nav scrollTop must be preserved on stats");

    settingsMod.navigateSection("cfg-proxy");
    assert.equal(findNode(navEl, (n) => n.getAttribute("data-settings-section") === "cfg-proxy"), proxyNavBtn, "navigating sections must reuse nav buttons in-place");
    assert.equal(proxyNavBtn.classList.contains("is-active"), true);
    assert.equal(navEl.scrollTop, 145, "navigating sections must preserve settings-nav scrollTop");
  }

  // --- c2. status.js: 5s /metrics refresh preserves <details.diag-raw-metrics> & <pre.diag-raw-pre> identity & scrollTop ---
  {
    const root = makeFakeEl("div");
    root.id = "view-status";
    root._connectedRoot = true;
    const registered = new Map();
    const intervals = new Map();
    let nextIntId = 1;
    let promBody = "kakera_disk_writes_total 10\nkakera_goroutines 42\n";

    class FakeElement { constructor() {} }
    class FakeNode { constructor() {} }

    const ctx = {
      console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
      Element: FakeElement,
      Node: FakeNode,
      performance: { now: () => 100 },
      setTimeout,
      clearTimeout,
      setInterval(fn) { const id = nextIntId++; intervals.set(id, fn); return id; },
      clearInterval(id) { intervals.delete(id); },
      document: {
        hidden: false,
        createElement: makeFakeEl,
        createDocumentFragment: makeFakeFragment,
        getElementById: (id) => (id === "view-status" ? root : null),
      },
      fetch: async () => ({
        ok: true,
        status: 200,
        headers: { get: () => "application/json" },
        json: async () => ({ status: "ok" }),
      }),
      kakera: {
        t: (_k, p, fb) => formatTpl(fb || _k, p),
        state: {
          connected: true,
          apiAvailable: true,
          pollEnabled: true,
          capabilities: { apiV1: true, hasMetrics: true, protocols: ["http", "bt"], features: ["metrics"] },
          globalStat: { counts: { active: 1 } },
        },
        api: { getText: async () => promBody },
        bus: { on: () => () => {} },
        register: (name, mod) => registered.set(name, mod),
      },
    };
    ctx.globalThis = ctx;
    ctx.window = ctx;

    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "status.js"), "utf8"), ctx, { filename: "js/status.js" });
    const statusMod = registered.get("status");
    statusMod.mount(root);
    statusMod.onViewActivate("status");
    await flush();

    const rawDetails = root.querySelector(".diag-raw-metrics");
    const rawPre = root.querySelector(".diag-raw-pre");
    assert.ok(rawDetails && rawPre, "expected .diag-raw-metrics and .diag-raw-pre");
    rawDetails.open = true;
    rawDetails.dispatch("toggle");
    rawPre.scrollTop = 210;
    rawPre.scrollLeft = 35;

    // Trigger 5s /metrics refresh interval with updated exposition text.
    promBody = "kakera_disk_writes_total 25\nkakera_goroutines 99\n";
    for (const fn of intervals.values()) fn();
    await flush();

    assert.equal(root.querySelector(".diag-raw-metrics"), rawDetails, "5s /metrics refresh must preserve <details class='diag-raw-metrics'> identity");
    assert.equal(root.querySelector(".diag-raw-pre"), rawPre, "5s /metrics refresh must preserve <pre class='diag-raw-pre'> identity");
    assert.equal(rawDetails.open, true, "5s /metrics refresh must preserve raw details open state");
    assert.equal(rawPre.scrollTop, 210, "5s /metrics refresh must preserve <pre> scrollTop");
    assert.equal(rawPre.scrollLeft, 35, "5s /metrics refresh must preserve <pre> scrollLeft");
    assert.ok(rawPre.textContent.includes("kakera_goroutines 99"), "5s /metrics refresh must update raw text in-place");

    // meta.kind === "stats" must also preserve raw details & pre identity/scrollTop.
    statusMod.onStateChange(ctx.kakera.state, { kind: "stats" });
    assert.equal(root.querySelector(".diag-raw-metrics"), rawDetails);
    assert.equal(root.querySelector(".diag-raw-pre"), rawPre);
    assert.equal(rawPre.scrollTop, 210);
    statusMod.onViewDeactivate("status");
  }

  // --- c3. SWR sub-panels: manual refresh keeps loaded content (no LOADING collapse) ---
  // 1) bt-bans.js
  {
    let deferredBanResp = null;
    let banPayload = {
      bt_enabled: true, anti_leech_enabled: true, mode: "ban",
      bans: [{
        prefix: "203.0.113.10/32",
        source: "manual",
        reason: "initial-ban",
        rule: "",
        client: "",
        peer_id: "",
        info_hash: "",
        uploaded_bytes: 0,
        banned_at: "2026-12-30T00:00:00Z",
        expires_at: "2026-12-31T00:00:00Z",
      }],
      rule_subscriptions: [],
    };
    const ctx = {
      console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
      URL, URLSearchParams, encodeURIComponent, TextEncoder, TextDecoder,
      document: { createElement: makeFakeEl, createDocumentFragment: makeFakeFragment },
    };
    ctx.globalThis = ctx;
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "bt-bans.js"), "utf8"), ctx, { filename: "js/bt-bans.js" });

    let tree = null;
    const mod = ctx.kakeraBtBans.create({
      kakera: {
        t: (_k, p, fb) => formatTpl(fb || _k, p),
        state: { capabilities: { apiV1: true } },
        apiFetch: async () => (deferredBanResp ? deferredBanResp.promise : banPayload),
        showToast() {},
        formatErrorDetail: (e) => String(e),
        formatBytes: (n) => String(n || 0) + " B",
        formatTimestamp: (v) => String(v || "--"),
      },
      isActive: () => true,
      requestRender: () => { tree = mod.renderSection(); },
    });
    mod.onActivate();
    await flush();
    assert.ok(collectText(tree).includes("203.0.113.10/32"), "bt-bans initial content must render");

    deferredBanResp = makeDeferred();
    const refreshBtn = findNode(tree, (n) => n.getAttribute("data-bt-ban-refresh") === "true");
    refreshBtn.dispatch("click");
    await flush();
    assert.equal(tree.getAttribute("data-bt-bans-status"), "ready", "bt-bans manual refresh must NOT collapse to loading status");
    assert.equal(findNode(tree, (n) => n.classList.contains("settings-loading")), null, "bt-bans manual refresh must NOT render .settings-loading");
    assert.ok(collectText(tree).includes("203.0.113.10/32"), "bt-bans manual refresh must retain loaded content while refreshing");
    assert.equal(findNode(tree, (n) => n.getAttribute("data-bt-ban-refresh") === "true").disabled, true);

    deferredBanResp.resolve(Object.assign({}, banPayload, {
      bans: [{ prefix: "198.51.100.7/32", source: "manual", reason: "updated-ban", banned_at: "2026-12-30T00:00:00Z", expires_at: "2026-12-31T00:00:00Z" }],
    }));
    deferredBanResp = null;
    await flush();
    assert.ok(collectText(tree).includes("198.51.100.7/32"));
    assert.equal(findNode(tree, (n) => n.getAttribute("data-bt-ban-refresh") === "true").disabled, false);
  }

  // 2) cookies.js
  {
    let deferredCookieResp = null;
    const cookiePayload = {
      total_cookies: 2, file_cookies: 1, runtime_cookies: 1,
      domains: [{ domain: "cdn.example.com", count: 2, sources: ["file", "runtime"], secure_count: 2, http_only_count: 1, session_count: 0, expired_count: 0, names: ["sid"] }],
    };
    const ctx = {
      console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
      URL, URLSearchParams, encodeURIComponent, TextEncoder, TextDecoder,
      document: { createElement: makeFakeEl, createDocumentFragment: makeFakeFragment },
    };
    ctx.globalThis = ctx;
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "cookies.js"), "utf8"), ctx, { filename: "js/cookies.js" });

    let tree = null;
    const mod = ctx.kakeraCookies.create({
      kakera: {
        t: (_k, p, fb) => formatTpl(fb || _k, p),
        state: { capabilities: { apiV1: true, hasHTTPCookies: true } },
        apiFetch: async () => (deferredCookieResp ? deferredCookieResp.promise : cookiePayload),
        showToast() {},
        showError() {},
        formatErrorDetail: (e) => String(e),
        formatBytes: (n) => String(n || 0) + " B",
      },
      isActive: () => true,
      requestRender: () => { tree = mod.renderSection(); },
    });
    mod.onActivate();
    await flush();
    assert.ok(collectText(tree).includes("cdn.example.com"), "cookies initial content must render");

    deferredCookieResp = makeDeferred();
    findNode(tree, (n) => n.getAttribute("data-cookies-refresh") === "true").dispatch("click");
    await flush();
    assert.equal(tree.getAttribute("data-cookies-status"), "ready", "cookies manual refresh must NOT collapse to loading status");
    assert.ok(collectText(tree).includes("cdn.example.com"), "cookies manual refresh must retain loaded domain table while refreshing");
    assert.equal(findNode(tree, (n) => n.getAttribute("data-cookies-refresh") === "true").disabled, true);

    deferredCookieResp.resolve(Object.assign({}, cookiePayload, {
      domains: [{ domain: "media.example.org", count: 1, sources: ["runtime"], secure_count: 1, http_only_count: 0, session_count: 0, expired_count: 0, names: ["tok"] }],
    }));
    deferredCookieResp = null;
    await flush();
    assert.ok(collectText(tree).includes("media.example.org"));
    assert.equal(findNode(tree, (n) => n.getAttribute("data-cookies-refresh") === "true").disabled, false);
  }

  // 3) taxonomy-panel.js
  {
    let deferredTaxCats = null;
    let deferredTaxTags = null;
    let cats = [{ name: "movies", count: 3, options: {} }];
    let tags = [{ name: "4k", count: 2 }];
    const ctx = {
      console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
      URL, URLSearchParams, encodeURIComponent, TextEncoder, TextDecoder,
      document: { createElement: makeFakeEl, createDocumentFragment: makeFakeFragment },
    };
    ctx.globalThis = ctx;
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "taxonomy-panel.js"), "utf8"), ctx, { filename: "js/taxonomy-panel.js" });

    let tree = null;
    const mod = ctx.kakeraTaxonomyPanel.create({
      kakera: {
        t: (_k, p, fb) => formatTpl(fb || _k, p),
        state: { capabilities: { apiV1: true, hasCategories: true, hasTags: true } },
        taxonomy: {
          hasCategories: () => true,
          hasTags: () => true,
          listCategories: async () => (deferredTaxCats ? deferredTaxCats.promise : cats),
          listTags: async () => (deferredTaxTags ? deferredTaxTags.promise : tags),
          getCategories: () => cats,
          getTags: () => tags,
          formatCategorySummary: () => [],
        },
        showToast() {},
        showError() {},
        formatErrorDetail: (e) => String(e),
      },
      isActive: () => true,
      requestRender: () => { tree = mod.renderSection(); },
    });
    mod.onActivate();
    await flush();
    assert.ok(collectText(tree).includes("movies"), "taxonomy initial content must render");

    deferredTaxCats = makeDeferred();
    deferredTaxTags = makeDeferred();
    findNode(tree, (n) => n.getAttribute("data-tax-refresh") === "true").dispatch("click");
    await flush();
    assert.equal(findNode(tree, (n) => n.classList.contains("settings-loading")), null, "taxonomy manual refresh must NOT collapse to .settings-loading");
    assert.ok(collectText(tree).includes("movies"), "taxonomy manual refresh must retain loaded categories while refreshing");
    assert.equal(findNode(tree, (n) => n.getAttribute("data-tax-refresh") === "true").disabled, true);

    cats = [{ name: "anime", count: 5, options: {} }];
    deferredTaxCats.resolve(cats);
    deferredTaxTags.resolve(tags);
    deferredTaxCats = null;
    deferredTaxTags = null;
    await flush();
    assert.ok(collectText(tree).includes("anime"));
    assert.equal(findNode(tree, (n) => n.getAttribute("data-tax-refresh") === "true").disabled, false);
  }

  // 4) automation.js
  {
    let deferredWatchStatus = null;
    let deferredWatchHist = null;
    const watchStatusV1 = {
      enabled: true, watch_enabled: true,
      dirs: [{ id: "w1", path: "/watch/torrents", enabled: true, mode: "bt", recursive: false, scanned_total: 4 }],
    };
    const watchHistV1 = { total: 1, limit: 25, offset: 0, items: [{ id: 1, watch_id: "w1", rel_path: "demo.torrent", status: "enqueued", processed_at: "2026-12-30T00:00:00Z" }] };
    const ctx = {
      console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
      URL, URLSearchParams, encodeURIComponent, TextEncoder, TextDecoder,
      document: { createElement: makeFakeEl, createDocumentFragment: makeFakeFragment, getElementById: () => null },
    };
    ctx.globalThis = ctx;
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, "js", "automation.js"), "utf8"), ctx, { filename: "js/automation.js" });

    let tree = null;
    const mod = ctx.kakeraAutomation.create({
      kakera: {
        t: (_k, p, fb) => formatTpl(fb || _k, p),
        state: { capabilities: { apiV1: true, hasRuntimeConfig: true } },
        apiFetch: async (url) => {
          if (url === "/kakera/api/v1/watch/status") {
            return deferredWatchStatus ? deferredWatchStatus.promise : watchStatusV1;
          }
          if (url.startsWith("/kakera/api/v1/watch/history")) {
            return deferredWatchHist ? deferredWatchHist.promise : watchHistV1;
          }
          return {};
        },
        showToast() {},
        showError() {},
        formatErrorDetail: (e) => String(e),
        formatBytes: (n) => String(n || 0) + " B",
        formatTimestamp: (v) => String(v || "--"),
      },
      isActive: () => true,
      requestRender: () => { tree = mod.renderSection(); },
    });
    mod.onActivate(true);
    await flush();
    assert.ok(collectText(tree).includes("/watch/torrents"), "automation initial watch content must render");

    deferredWatchStatus = makeDeferred();
    deferredWatchHist = makeDeferred();
    mod.refreshCurrentTab(true);
    await flush();
    assert.equal(findNode(tree, (n) => n.classList.contains("settings-loading")), null, "automation manual refresh must NOT collapse to .settings-loading");
    assert.ok(collectText(tree).includes("/watch/torrents"), "automation manual refresh must retain loaded watch dirs while refreshing");
    assert.ok(collectText(tree).includes("demo.torrent"), "automation manual refresh must retain loaded watch history while refreshing");

    deferredWatchStatus.resolve({
      enabled: true, watch_enabled: true,
      dirs: [{ id: "w1", path: "/watch/updated", enabled: true, mode: "bt", recursive: false, scanned_total: 5 }],
    });
    deferredWatchHist.resolve(watchHistV1);
    deferredWatchStatus = null;
    deferredWatchHist = null;
    await flush();
    assert.ok(collectText(tree).includes("/watch/updated"));
  }
}

async function testDetailDesktopViewportFit() {
  const workspace = makeFakeEl("div");
  workspace.id = "tasks-workspace";
  workspace._connectedRoot = true;
  const tasksMount = makeFakeEl("div");
  tasksMount.id = "tasks-mount";
  const detailMount = makeFakeEl("div");
  detailMount.id = "detail-drawer-mount";
  const topbar = makeFakeEl("header");
  topbar.className = "topbar";
  const statsGrid = makeFakeEl("section");
  statsGrid.className = "stats-grid";
  const addPanel = makeFakeEl("section");
  addPanel.id = "add-panel";
  const alertBanner = makeFakeEl("div");
  alertBanner.id = "alert-banner";
  workspace.append(tasksMount, detailMount);

  // Controllable layout geometry (mirrors 2000x959 desktop screenshot + dynamic scroll/resize).
  let vpW = 2000;
  let vpH = 959;
  let scrollY = 0;
  let topbarH = 58;
  let wsDocTop = 212;
  let tasksH = 550;

  topbar.getBoundingClientRect = () => ({ top: 0, bottom: topbarH, height: topbarH, width: vpW });
  workspace.getBoundingClientRect = () => ({ top: wsDocTop - scrollY, width: 1400, height: Math.max(tasksH, 400) });
  tasksMount.getBoundingClientRect = () => ({ top: wsDocTop - scrollY, width: 620, height: tasksH });

  const winListeners = new Map();
  let roInstances = 0;
  let roDisconnects = 0;
  let roObservedCount = 0;
  let roCallback = null;
  class FakeResizeObserver {
    constructor(cb) {
      roInstances++;
      roCallback = cb;
      this._els = [];
    }
    observe(el) {
      this._els.push(el);
      roObservedCount++;
    }
    disconnect() {
      roDisconnects++;
      this._els = [];
    }
  }

  const tasksById = new Map([
    ["00000000000000f1", {
      id: "00000000000000f1",
      name: "ViewportFitTask",
      protocol: "bt",
      state: "seeding",
      dir: "/downloads",
      progress: { total_length: 4096, completed_length: 4096, uploaded_length: 256 },
      metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0 },
    }],
  ]);

  const registered = new Map();
  const t = (key, params, fb) => formatTpl(fb !== undefined ? fb : key, params);

  const ctx = {
    console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    URL, URLSearchParams, encodeURIComponent, decodeURIComponent, TextEncoder, TextDecoder,
    ResizeObserver: FakeResizeObserver,
    getComputedStyle: () => ({ fontSize: "16px" }),
    requestAnimationFrame: (fn) => { fn(); return 1; },
    cancelAnimationFrame: () => {},
    setTimeout,
    clearTimeout,
    setInterval: () => 1,
    clearInterval: () => {},
    get innerWidth() { return vpW; },
    get innerHeight() { return vpH; },
    get scrollY() { return scrollY; },
    matchMedia: (q) => {
      const m = String(q).match(/min-width:\s*(\d+)px/);
      return { matches: m ? vpW >= Number(m[1]) : false };
    },
    addEventListener(ev, fn) {
      if (!winListeners.has(ev)) winListeners.set(ev, new Set());
      winListeners.get(ev).add(fn);
    },
    removeEventListener(ev, fn) {
      if (winListeners.has(ev)) winListeners.get(ev).delete(fn);
    },
    document: {
      hidden: false,
      activeElement: null,
      documentElement: {
        get clientHeight() { return vpH; },
      },
      createElement: makeFakeEl,
      createDocumentFragment: makeFakeFragment,
      getElementById(id) {
        if (id === "tasks-workspace") return workspace;
        if (id === "tasks-mount") return tasksMount;
        if (id === "detail-drawer-mount") return detailMount;
        if (id === "add-panel") return addPanel;
        if (id === "alert-banner") return alertBanner;
        return null;
      },
      querySelector(sel) {
        if (sel === ".topbar") return topbar;
        if (sel === "#view-tasks .stats-grid") return statsGrid;
        return null;
      },
      addEventListener() {},
    },
    kakera: {
      t,
      i18nKey: (k) => k,
      renderMessage: (d) => (typeof d === "string" ? d : t(d.key || "", d.params || null, d.fallback !== undefined ? d.fallback : d.key)),
      formatBytes: (n) => String(n || 0) + " B",
      formatSpeed: (n) => String(n || 0) + " B/s",
      formatETA: () => "--",
      formatTimestamp: (v) => String(v || "--"),
      formatProtocol: (p) => String(p || "bt").toUpperCase(),
      normalizeProtocol: (p) => String(p || "bt"),
      formatState: (s) => String(s || "seeding"),
      formatErrorKind: (k) => String(k || ""),
      formatErrorDetail: (e) => String((e && e.message) || e || ""),
      deriveTaskName: (tk) => tk.name || tk.id,
      showToast() {},
      showError() {},
      toast() {},
      refreshAll: () => Promise.resolve(true),
      register: (name, mod) => registered.set(name, mod),
      state: { locale: "en", tasksById, capabilities: { apiV1: true, hasBT: true } },
      bus: { on: () => () => {}, emit() {} },
      apiFetch: async (url) => {
        if (url.endsWith("/options")) return { effective: {}, overrides: {} };
        return tasksById.get("00000000000000f1");
      },
    },
  };
  ctx.globalThis = ctx;
  ctx.window = ctx;

  for (const rel of ["js/config-validators.js", "js/task-options.js", "js/detail.js"]) {
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
  }

  const dispatchWin = (ev) => {
    for (const fn of Array.from(winListeners.get(ev) || [])) fn({});
  };
  const detailMod = registered.get("detail");
  detailMod.mount();
  detailMod.open("00000000000000f1");
  await flush();

  const rootRef = detailMount.querySelector(".detail-root");
  assert.ok(rootRef, "expected .detail-root");
  assert.equal(roInstances, 1, "expected ResizeObserver instantiated once on open");
  assert.equal(roObservedCount, 5, "expected ResizeObserver observing 5 acyclic layout siblings");

  // 1) Initial 2000x959 desktop screenshot geometry (2 short tasks, scrollY=0):
  //    stickyTop = 58 + 14 = 72px; detail card fits from y=212 to y=945 => blockSize = 733px!
  assert.equal(rootRef.style.getPropertyValue("--detail-sticky-top"), "72px");
  assert.equal(rootRef.style.getPropertyValue("--detail-block-size"), "733px");
  assert.equal(rootRef.classList.contains("detail-root--clipped-bottom"), false);

  // Scrolling down 56px to reveal footer on a short task list MUST NOT grow .detail-root (zero feedback loop).
  scrollY = 56;
  dispatchWin("scroll");
  assert.equal(rootRef.style.getPropertyValue("--detail-block-size"), "733px");

  // 2) Long task list (tasksH=2200): stays 733px at scrollY=0, expands smoothly to 873px when scrolled past stats!
  scrollY = 0;
  tasksH = 2200;
  roCallback();
  assert.equal(rootRef.style.getPropertyValue("--detail-block-size"), "733px");

  scrollY = 200;
  dispatchWin("scroll");
  assert.equal(rootRef.style.getPropertyValue("--detail-block-size"), "873px");
  assert.equal(rootRef.classList.contains("detail-root--clipped-bottom"), false);

  // Scrolling to very bottom of long page (footer 70px visible => effectivePaneBottom = 889px):
  // clamps blockSize to 889 - 72 = 817px so header never slides behind .topbar!
  scrollY = wsDocTop + tasksH - (vpH - 70);
  dispatchWin("scroll");
  assert.equal(rootRef.style.getPropertyValue("--detail-block-size"), "817px");

  // 3) Wrapped 2-row topbar (height=104) at narrow desktop (1040x768): stickyTop adapts to 118px.
  vpW = 1040;
  vpH = 768;
  topbarH = 104;
  wsDocTop = 365;
  scrollY = 0;
  dispatchWin("resize");
  assert.equal(rootRef.style.getPropertyValue("--detail-sticky-top"), "118px");
  assert.equal(rootRef.style.getPropertyValue("--detail-block-size"), "389px");
  assert.equal(rootRef.classList.contains("detail-root--clipped-bottom"), false);

  // 4) Extreme case: #add-panel open pushes workspace near bottom of a 640px viewport (wsDocTop=540).
  //    Floor 320px extends past viewport => sets detail-root--clipped-bottom so scroll chaining unblocks!
  vpH = 640;
  topbarH = 58;
  wsDocTop = 540;
  scrollY = 0;
  roCallback();
  assert.equal(rootRef.style.getPropertyValue("--detail-block-size"), "320px");
  assert.equal(rootRef.classList.contains("detail-root--clipped-bottom"), true);

  // Once user scrolls workspace into view (scrollY=400), clipped-bottom clears and detail expands cleanly.
  scrollY = 400;
  dispatchWin("scroll");
  assert.equal(rootRef.classList.contains("detail-root--clipped-bottom"), false);
  assert.equal(rootRef.style.getPropertyValue("--detail-block-size"), "486px");

  // 5) Narrow mobile viewport (<1024px) clears desktop custom properties & clipped flag.
  vpW = 900;
  dispatchWin("resize");
  assert.equal(rootRef.style.getPropertyValue("--detail-sticky-top"), "");
  assert.equal(rootRef.style.getPropertyValue("--detail-block-size"), "");
  assert.equal(rootRef.classList.contains("detail-root--clipped-bottom"), false);

  // 6) closeDrawer() disconnects ResizeObserver and removes window listeners (zero leaks).
  detailMod.close();
  assert.equal(roDisconnects, 1, "closeDrawer() must disconnect ResizeObserver");
  assert.equal((winListeners.get("scroll") || new Set()).size, 0, "closeDrawer() must remove scroll listener");
  assert.equal((winListeners.get("resize") || new Set()).size, 0, "closeDrawer() must remove resize listener");
}

async function testDetailAsyncRefreshAndOptionsRebuildRegressions() {
  const workspace = makeFakeEl("div");
  workspace.id = "tasks-workspace";
  workspace._connectedRoot = true;
  const detailMount = makeFakeEl("div");
  detailMount.id = "detail-drawer-mount";
  workspace.appendChild(detailMount);

  const tasksById = new Map();
  const completedTask = {
    id: "00000000000000c3",
    name: "Completed-Task",
    protocol: "http",
    state: "completed",
    dir: "/downloads/done",
    category: "movies",
    tags: ["hd"],
    uris: ["https://example.com/done.bin"],
    files: [{ index: 0, path: "done.bin", length: 1000, completed_length: 1000, selected: true, priority: 0 }],
    progress: { total_length: 1000, completed_length: 1000, uploaded_length: 0 },
    metrics: { download_speed: 0, upload_speed: 0, connections: 0, num_seeders: 0, verified_length: 0 },
  };
  const activeTask = {
    id: "00000000000000d4",
    name: "Active-Options-Task",
    protocol: "http",
    state: "active",
    dir: "/downloads/act",
    uris: ["https://example.com/act.bin"],
    files: [{ index: 0, path: "act.bin", length: 2000, completed_length: 500, selected: true, priority: 0 }],
    progress: { total_length: 2000, completed_length: 500, uploaded_length: 0 },
    metrics: { download_speed: 1024, upload_speed: 0, connections: 1, num_seeders: 0, verified_length: 0 },
  };
  tasksById.set(completedTask.id, completedTask);
  tasksById.set(activeTask.id, activeTask);

  let holdTaskGets = false;
  const pendingGets = [];
  const pendingOptionPatches = [];
  const optionsById = new Map([
    [completedTask.id, { effective: { max_download_limit: "0" }, overrides: {} }],
    [activeTask.id, { effective: { max_download_limit: "0" }, overrides: {} }],
  ]);

  const registered = new Map();
  const t = (key, params, fb) => formatTpl(fb !== undefined ? fb : key, params);

  const ctx = {
    console, Date, Math, Object, Array, Set, Map, JSON, Error, Number, String, Boolean, Promise,
    URL, URLSearchParams, encodeURIComponent, decodeURIComponent, TextEncoder, TextDecoder,
    setTimeout, clearTimeout,
    setInterval: () => 1,
    clearInterval: () => {},
    document: {
      hidden: false,
      activeElement: null,
      createElement: makeFakeEl,
      createDocumentFragment: makeFakeFragment,
      getElementById(id) {
        if (id === "tasks-workspace") return workspace;
        if (id === "detail-drawer-mount") return detailMount;
        return null;
      },
      querySelector: () => null,
      getSelection: () => ({ isCollapsed: true, rangeCount: 0, anchorNode: null, focusNode: null, toString: () => "" }),
      addEventListener() {},
    },
    kakera: {
      t,
      i18nKey: (k) => k,
      renderMessage: (d) => (typeof d === "string" ? d : t(d.key || "", d.params || null, d.fallback !== undefined ? d.fallback : d.key)),
      formatBytes: (n) => String(n || 0) + " B",
      formatSpeed: (n) => String(n || 0) + " B/s",
      formatETA: () => "--",
      formatTimestamp: (v) => String(v || "--"),
      formatProtocol: (p) => String(p || "http").toUpperCase(),
      normalizeProtocol: (p) => String(p || "http"),
      formatState: (s) => String(s || "active"),
      formatErrorKind: (k) => String(k || ""),
      formatErrorDetail: (e) => String((e && e.message) || e || ""),
      deriveTaskName: (tk) => tk.name || tk.id,
      showToast() {},
      showError() {},
      toast() {},
      refreshAll: () => Promise.resolve(true),
      register: (name, mod) => registered.set(name, mod),
      state: {
        locale: "en",
        tasksById,
        capabilities: { apiV1: true, hasCategories: true, hasTags: true },
      },
      bus: { on: () => () => {}, emit() {} },
      taxonomy: {
        isAvailable: () => true,
        getCategories: () => [{ name: "movies" }, { name: "anime" }],
        getTags: () => [{ name: "hd" }, { name: "archive" }],
        createTagChip(name) {
          const el = makeFakeEl("span");
          el.className = "tag-chip";
          el.textContent = name;
          return el;
        },
        parseTagInput: (raw) => ({ ok: true, tags: String(raw || "").split(",").map((s) => s.trim()).filter(Boolean) }),
        setTaskCategory: async (id, cat) => {
          const next = Object.assign({}, tasksById.get(id), { category: cat || "" });
          tasksById.set(id, next);
          return next;
        },
        addTaskTags: async (id, tags) => {
          const prev = tasksById.get(id);
          const next = Object.assign({}, prev, { tags: Array.from(new Set([...(prev.tags || []), ...tags])) });
          tasksById.set(id, next);
          return next;
        },
      },
      async apiFetch(url, opts) {
        const method = (opts && opts.method) || "GET";
        const mTask = url.match(/^\/kakera\/api\/v1\/tasks\/([^/?]+)$/);
        if (mTask && method === "GET") {
          const id = decodeURIComponent(mTask[1]);
          if (holdTaskGets) {
            return await new Promise((resolve, reject) => pendingGets.push({ id, resolve, reject }));
          }
          return Object.assign({}, tasksById.get(id));
        }
        const mOpts = url.match(/^\/kakera\/api\/v1\/tasks\/([^/?]+)\/options$/);
        if (mOpts && method === "GET") {
          return optionsById.get(decodeURIComponent(mOpts[1])) || { effective: {}, overrides: {} };
        }
        if (mOpts && method === "PATCH") {
          const id = decodeURIComponent(mOpts[1]);
          return await new Promise((resolve, reject) => pendingOptionPatches.push({ id, body: opts.body, resolve, reject }));
        }
        throw new Error("unexpected apiFetch: " + method + " " + url);
      },
    },
  };
  ctx.globalThis = ctx;
  ctx.window = ctx;

  for (const rel of ["js/config-validators.js", "js/task-options.js", "js/detail.js"]) {
    vm.runInNewContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
  }

  const detailMod = registered.get("detail");
  detailMod.mount();

  // Regression 1 (P1-3): mutation superseding an in-flight manual loadTaskDetail(false) on a stopped task
  // must clear manualRefreshing so the Refresh button does not deadlock disabled forever.
  holdTaskGets = true;
  detailMod.open(completedTask.id);
  await flush();

  const refreshBtn = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.textContent === "Refresh");
  assert.ok(refreshBtn, "expected Refresh button in detail header");
  assert.equal(refreshBtn.disabled, true, "setup: Refresh button disabled while manual loadTaskDetail(false) is in flight");
  assert.equal(pendingGets.length, 1, "setup: expected 1 held task GET");

  const catSel = findNode(detailMount, (n) => n.id === "detail-category-select");
  assert.ok(catSel, "expected #detail-category-select on Overview");
  catSel.value = "anime";
  catSel.dispatch("change");
  await flush();

  assert.equal(refreshBtn.disabled, false, "P1-3: mutation superseding loadSeq must re-enable Refresh button immediately");

  // Resolving the superseded stale GET must neither overwrite category nor re-disable Refresh.
  pendingGets.shift().resolve(Object.assign({}, completedTask, { category: "movies" }));
  await flush();
  assert.equal(refreshBtn.disabled, false, "P1-3: superseded GET settlement must leave Refresh button enabled");
  assert.equal(findNode(detailMount, (n) => n.id === "detail-category-select").value, "anime", "P1-3: superseded GET must not overwrite mutated category");

  // Regression 2 (P1-4): Options PATCH resolving or failing after locale rebuild / tab rebuild
  // must update the newly mounted live OptionsController rather than the detached old closure.
  holdTaskGets = false;
  detailMod.open(activeTask.id);
  await flush();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "options").dispatch("click");
  await flush();

  const optInput1 = findNode(detailMount, (n) => n.id === "detail-opt-max_download_limit");
  const optForm1 = findNode(detailMount, (n) => n.classList.contains("detail-options-form"));
  assert.ok(optInput1 && optForm1, "expected Options form and #detail-opt-max_download_limit");
  optInput1.value = "2M";
  optInput1.dispatch("input");
  optForm1.dispatch("submit");
  await flush();

  assert.equal(pendingOptionPatches.length, 1, "setup: expected 1 held options PATCH");
  assert.equal(optInput1.disabled, true, "setup: options input disabled while saving");

  // Rebuild OptionsController via locale change while PATCH is in flight.
  detailMod.onLocaleChange();
  await flush();
  const optInputLocale = findNode(detailMount, (n) => n.id === "detail-opt-max_download_limit");
  assert.notEqual(optInputLocale, optInput1, "setup: locale change must mount a fresh OptionsController");
  assert.equal(optInputLocale.disabled, true, "setup: newly mounted input starts disabled while optionsSaving=true");

  // Reject PATCH: live rebuilt OptionsController must unlock immediately (no deadlock!).
  pendingOptionPatches.shift().reject(new Error("validation failed"));
  await flush();
  const optSaveBtnLocale = findNode(detailMount, (n) => n.tagName === "BUTTON" && n.type === "submit");
  assert.equal(optInputLocale.disabled, false, "P1-4: failed PATCH must re-enable live rebuilt options input");
  assert.equal(optSaveBtnLocale.disabled, false, "P1-4: failed PATCH must re-enable live Save button with preserved draft");

  // Submit again, switch tabs (options -> overview -> options) while PATCH is in flight, then resolve PATCH
  // while holding the subsequent silent GET so only the PATCH success path can unlock the live controller.
  findNode(detailMount, (n) => n.classList.contains("detail-options-form")).dispatch("submit");
  await flush();
  assert.equal(pendingOptionPatches.length, 1, "setup: expected 2nd held options PATCH");

  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "overview").dispatch("click");
  await flush();
  findNode(detailMount, (n) => n.getAttribute("data-detail-tab") === "options").dispatch("click");
  await flush();

  const optInputTab = findNode(detailMount, (n) => n.id === "detail-opt-max_download_limit");
  assert.notEqual(optInputTab, optInputLocale, "setup: tab round-trip must mount a fresh OptionsController");
  assert.equal(optInputTab.disabled, true, "setup: tab-rebuilt input starts disabled while optionsSaving=true");

  holdTaskGets = true;
  const savedRes = { effective: { max_download_limit: "2M" }, overrides: { max_download_limit: "2M" } };
  optionsById.set(activeTask.id, savedRes);
  pendingOptionPatches.shift().resolve(savedRes);
  await flush();

  assert.equal(optInputTab.disabled, false, "P1-4: succeeded PATCH must re-enable live tab-rebuilt options input before silent GET settles");
  assert.equal(optInputTab.value, "2M", "P1-4: succeeded PATCH must sync saved value into live tab-rebuilt options input");
  assert.equal(findNode(detailMount, (n) => n.tagName === "BUTTON" && n.type === "submit").disabled, true, "P1-4: Save button disabled once draft is cleared");

  detailMod.close();
}

async function main() {
  await testDetailPersistentShellScrollAndGuards();
  await testDetailDesktopViewportFit();
  await testDetailAsyncRefreshAndOptionsRebuildRegressions();
  await testAppAndTasksScrollPreservation();
  await testSettingsStatusAndSWRSubPanels();
}

main().then(() => process.exit(0)).catch((err) => { console.error(err); process.exit(1); });
`
