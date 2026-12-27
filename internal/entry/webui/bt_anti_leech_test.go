package webui

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestBTAntiLeechStaticContracts(t *testing.T) {
	defer goleak.VerifyNone(t)

	wantBTAntiLeechKeys := []string{
		"bt.anti_leech.allowed_cidrs",
		"bt.anti_leech.allowed_client_names",
		"bt.anti_leech.allowed_peer_ids",
		"bt.anti_leech.ban_ttl",
		"bt.anti_leech.blocked_cidrs",
		"bt.anti_leech.blocked_client_names",
		"bt.anti_leech.blocked_peer_ids",
		"bt.anti_leech.enabled",
		"bt.anti_leech.ignore_private_ips",
		"bt.anti_leech.max_progress_diff",
		"bt.anti_leech.max_rewind_diff",
		"bt.anti_leech.max_unreported_bytes",
		"bt.anti_leech.max_upload_ratio",
		"bt.anti_leech.min_torrent_size",
		"bt.anti_leech.min_upload_bytes",
		"bt.anti_leech.mode",
		"bt.anti_leech.persist_bans",
		"bt.anti_leech.progress_cheat_enabled",
		"bt.anti_leech.rule_refresh_interval",
		"bt.anti_leech.rule_subscribe_urls",
		"bt.anti_leech.stall_upload_min_bytes",
		"bt.anti_leech.stall_upload_pause_enabled",
		"bt.anti_leech.stall_upload_timeout",
		"bt.anti_leech.strict_tit_for_tat",
		"bt.anti_leech.use_builtin_rules",
	}

	rtRaw, err := os.ReadFile(filepath.Join("assets", "js", "runtime-config.js"))
	if err != nil {
		t.Fatalf("read runtime-config.js: %v", err)
	}
	rtSrc := string(rtRaw)

	keyRE := regexp.MustCompile(`key:\s*"(bt\.anti_leech\.[a-z_]+)"`)
	matches := keyRE.FindAllStringSubmatch(rtSrc, -1)
	seen := make([]string, 0, len(matches))
	for _, m := range matches {
		seen = append(seen, m[1])
	}
	slices.Sort(seen)
	if !slices.Equal(seen, wantBTAntiLeechKeys) {
		t.Fatalf("runtime-config.js bt.anti_leech keys mismatch:\ngot:  %v\nwant: %v", seen, wantBTAntiLeechKeys)
	}

	for _, needle := range []string{
		`id: "rt-bt-anti-leech"`,
		`id: "core"`,
		`id: "download"`,
		`id: "lists"`,
		`id: "progress"`,
		`data-rt-action", "open-bt-bans"`,
		`host.refreshBTBans()`,
	} {
		if !strings.Contains(rtSrc, needle) {
			t.Errorf("runtime-config.js missing required token %q", needle)
		}
	}

	settingsRaw, err := os.ReadFile(filepath.Join("assets", "js", "settings.js"))
	if err != nil {
		t.Fatalf("read settings.js: %v", err)
	}
	settingsSrc := string(settingsRaw)

	for _, needle := range []string{
		`"bt-bans"`,
		`"/api/v2/bt/bans"`,
		`"/api/v2/bt/rules/refresh"`,
		`"data-bt-rules-refresh"`,
		`encodeURIComponent(prefix)`,
		`kakera.confirm`,
		`preserveError: true`,
		`mutatingAction`,
	} {
		if !strings.Contains(settingsSrc, needle) {
			t.Errorf("settings.js missing required token %q", needle)
		}
	}

	if strings.Contains(settingsSrc, `reasonInput.maxLength`) {
		t.Error("settings.js must not set reasonInput.maxLength (HTML maxlength counts UTF-16 code units, not UTF-8 bytes); enforce 128 UTF-8 bytes in JS instead")
	}

	for name, src := range map[string]string{
		"runtime-config.js": rtSrc,
		"settings.js":       settingsSrc,
	} {
		for _, sink := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"} {
			if strings.Contains(src, sink) {
				t.Errorf("%s contains forbidden HTML sink %q", name, sink)
			}
		}
	}
}
