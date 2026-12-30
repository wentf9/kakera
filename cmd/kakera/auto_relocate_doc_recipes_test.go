package main

import (
	jsonv2 "encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
)

func extractMarkedDocFences(t *testing.T, markdown, markerPrefix, wantLang string) ([]string, map[string]string) {
	t.Helper()
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var ids []string
	blocks := make(map[string]string)
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(trimmed, markerPrefix) || !strings.HasSuffix(trimmed, "-->") {
			continue
		}
		id := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, markerPrefix), "-->"))
		if id == "" {
			t.Fatalf("line %d: empty marker id for %q", i+1, markerPrefix)
		}
		if _, dup := blocks[id]; dup {
			t.Fatalf("line %d: duplicate marker %q id %q", i+1, markerPrefix, id)
		}
		body, nextIdx := readFollowingCodeFence(t, lines, i+1, wantLang, id)
		ids = append(ids, id)
		blocks[id] = body
		i = nextIdx
	}
	return ids, blocks
}

func readFollowingCodeFence(t *testing.T, lines []string, start int, wantLang, id string) (string, int) {
	t.Helper()
	openIdx := start
	for openIdx < len(lines) && strings.TrimSpace(lines[openIdx]) == "" {
		openIdx++
	}
	wantOpen := "```" + wantLang
	if openIdx >= len(lines) || strings.TrimSpace(lines[openIdx]) != wantOpen {
		t.Fatalf("marker %q: expected %q fence after line %d", id, wantOpen, start)
	}
	for closeIdx := openIdx + 1; closeIdx < len(lines); closeIdx++ {
		if strings.TrimSpace(lines[closeIdx]) == "```" {
			return strings.Join(lines[openIdx+1:closeIdx], "\n"), closeIdx
		}
	}
	t.Fatalf("marker %q: unclosed %q code fence starting at line %d", id, wantOpen, openIdx+1)
	return "", len(lines)
}

func verifyDocRelocateRecipePair(t *testing.T, id, yamlBody, jsonBody string) {
	t.Helper()

	var cliRule cli.RelocateRuleConfigDTO
	if err := jsonv2.Unmarshal([]byte(jsonBody), &cliRule, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("recipe %q CLI JSON decode failed: %v", id, err)
	}
	if cliRule.ID != id || len(cliRule.Locators) == 0 {
		t.Fatalf("recipe %q CLI DTO mismatch: id=%q locators=%d", id, cliRule.ID, len(cliRule.Locators))
	}

	var apiRule api.RelocateRuleConfigDTO
	if err := jsonv2.Unmarshal([]byte(jsonBody), &apiRule, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("recipe %q API JSON decode failed: %v", id, err)
	}
	apiConverted, err := relocateRuleFromDTO(&apiRule)
	if err != nil {
		t.Fatalf("recipe %q relocateRuleFromDTO failed: %v", id, err)
	}
	if _, err := automation.CompileRelocateRule(apiConverted, pathalg.LocalPathFlavorPOSIX, nil); err != nil {
		t.Fatalf("recipe %q API compiled rule failed: %v", id, err)
	}

	var autoRule automation.RelocateRuleConfig
	if err := jsonv2.Unmarshal([]byte(jsonBody), &autoRule, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("recipe %q automation JSON decode failed: %v", id, err)
	}
	compiledJSON, err := automation.CompileRelocateRule(autoRule, pathalg.LocalPathFlavorPOSIX, nil)
	if err != nil {
		t.Fatalf("recipe %q automation.CompileRelocateRule(JSON) failed: %v", id, err)
	}
	if compiledJSON.ID != id || !compiledJSON.DryRun {
		t.Fatalf("recipe %q JSON compiled rule must have id=%q and dry_run=true, got id=%q dry_run=%v", id, id, compiledJSON.ID, compiledJSON.DryRun)
	}
	if !config.RelocateRulesEqual([]automation.RelocateRuleConfig{apiConverted}, []automation.RelocateRuleConfig{autoRule}) {
		t.Fatalf("recipe %q API DTO round-trip diverged from automation.RelocateRuleConfig", id)
	}

	cfg, err := config.LoadFromReader(strings.NewReader(yamlBody), nil)
	if err != nil {
		t.Fatalf("recipe %q config.LoadFromReader(YAML) failed: %v", id, err)
	}
	if len(cfg.Automation.Relocate.Rules) != 1 {
		t.Fatalf("recipe %q YAML expected 1 rule, got %d", id, len(cfg.Automation.Relocate.Rules))
	}
	yamlRule := cfg.Automation.Relocate.Rules[0]
	compiledYAML, err := automation.CompileRelocateRule(yamlRule, pathalg.LocalPathFlavorPOSIX, nil)
	if err != nil {
		t.Fatalf("recipe %q automation.CompileRelocateRule(YAML) failed: %v", id, err)
	}
	if compiledYAML.ID != compiledJSON.ID || len(compiledYAML.Locators) != len(compiledJSON.Locators) {
		t.Fatalf("recipe %q YAML vs JSON mismatch: yaml=(id=%q locs=%d) json=(id=%q locs=%d)",
			id, compiledYAML.ID, len(compiledYAML.Locators), compiledJSON.ID, len(compiledJSON.Locators))
	}
	for i := range compiledYAML.Locators {
		if compiledYAML.Locators[i].Kind != compiledJSON.Locators[i].Kind {
			t.Fatalf("recipe %q locator[%d] kind mismatch: yaml=%v json=%v",
				id, i, compiledYAML.Locators[i].Kind, compiledJSON.Locators[i].Kind)
		}
	}
	yamlAsDryRun := yamlRule
	yamlAsDryRun.Action.DryRun = true
	if !config.RelocateRulesEqual([]automation.RelocateRuleConfig{yamlAsDryRun}, []automation.RelocateRuleConfig{autoRule}) {
		t.Fatalf("recipe %q YAML and JSON rule definitions drifted (ignoring action.dry_run)", id)
	}
}

func TestAutoRelocateDocRecipesValid(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	docPath := filepath.Join("..", "..", "docs", "guide", "auto-relocate.md")
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	markdown := string(raw)

	wantIDs := []string{
		"openlist-local-scan",
		"openlist-transfer",
		"radarr-imported",
		"rclone-ndjson-log",
		"ssd-to-hdd-archive",
		"custom-organizer-api",
	}

	yamlIDs, yamlBlocks := extractMarkedDocFences(t, markdown, "<!-- relocate-recipe-yaml:", "yaml")
	jsonIDs, jsonBlocks := extractMarkedDocFences(t, markdown, "<!-- relocate-recipe-json:", "json")
	if !slices.Equal(yamlIDs, wantIDs) {
		t.Fatalf("YAML recipe markers mismatch:\ngot:  %v\nwant: %v", yamlIDs, wantIDs)
	}
	if !slices.Equal(jsonIDs, wantIDs) {
		t.Fatalf("JSON recipe markers mismatch:\ngot:  %v\nwant: %v", jsonIDs, wantIDs)
	}

	for _, id := range wantIDs {
		t.Run(id, func(t *testing.T) {
			verifyDocRelocateRecipePair(t, id, yamlBlocks[id], jsonBlocks[id])
		})
	}
}
