package cli

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

const maxConfigValueAlignWidth = 48

func FormatConfigUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n")
	fmt.Fprintf(&b, "  %s config [get] [flags] [key-or-section...]\n", prog)
	fmt.Fprintf(&b, "  %s config set [flags] <key=value>...\n", prog)
	fmt.Fprintf(&b, "  %s config set [flags] <key> <value>\n", prog)
	fmt.Fprintf(&b, "  %s config reset [flags] <key-or-pattern...>\n", prog)
	fmt.Fprintf(&b, "  %s config reload [flags]\n", prog)
	fmt.Fprintf(&b, "  %s config options [get] [flags] [key...]\n", prog)
	fmt.Fprintf(&b, "  %s config options set [flags] <key=value>...\n", prog)
	fmt.Fprintf(&b, "  %s config options set [flags] <key> <value>\n\n", prog)
	b.WriteString("Actions:\n")
	b.WriteString("  get                  Inspect runtime configuration (default when omitted)\n")
	b.WriteString("  set                  Patch one or more runtime configuration keys\n")
	b.WriteString("  reset                Clear persisted DB and/or ephemeral runtime overrides\n")
	b.WriteString("  reload               Reload configuration from the YAML file on disk\n")
	b.WriteString("  options [get|set]    Inspect or patch global download options (/api/v2/options)\n\n")
	b.WriteString("Action Flags:\n")
	b.WriteString("      --overrides-only       (get) Show only non-default or overridden keys\n")
	b.WriteString("      --temporary            (set) Apply only in memory without persisting to SQLite\n")
	b.WriteString("      --raw-json             (set / options set) Parse values as raw JSON literals\n")
	b.WriteString("      --scope <scope>        (reset) Override layer to clear: all, db, runtime (default all)\n")
	b.WriteString("  -f, --force                (reload) Clear ephemeral runtime overrides before reloading YAML\n\n")
	b.WriteString("Client Flags:\n")
	appendClientFlagsUsage(&b, "config")
	return b.String()
}

func flattenConfigMap(cfg map[string]any) map[string]any {
	out := make(map[string]any, len(cfg)*4)
	flattenConfigNode("", cfg, out)
	return out
}

func flattenConfigNode(prefix string, node map[string]any, out map[string]any) {
	for _, k := range slices.Sorted(maps.Keys(node)) {
		full := k
		if prefix != "" {
			full = prefix + "." + k
		}
		val := node[k]
		if _, isLeaf := LookupRuntimeConfigFieldMeta(full); isLeaf {
			out[full] = val
			continue
		}
		if child, ok := val.(map[string]any); ok {
			flattenConfigNode(full, child, out)
			continue
		}
		out[full] = val
	}
}

func matchesAnyKnownRuntimeConfigFilter(filter string) bool {
	trimmed := strings.TrimSpace(filter)
	if trimmed == "" || strings.ContainsRune(trimmed, '=') {
		return false
	}
	for _, meta := range AllRuntimeConfigFieldMeta() {
		if matchConfigFilter(trimmed, meta.Key) {
			return true
		}
	}
	return false
}

func matchConfigFilter(filter, key string) bool {
	trimmed := strings.TrimSpace(filter)
	if trimmed == "" {
		return false
	}
	if trimmed == "*" {
		return true
	}
	if prefix, hasDotStar := strings.CutSuffix(trimmed, ".*"); hasDotStar {
		return prefix != "" && strings.HasPrefix(key, prefix+".")
	}
	if strings.ContainsRune(trimmed, '*') {
		return matchStarPattern(trimmed, key)
	}
	return key == trimmed || strings.HasPrefix(key, trimmed+".")
}

func matchStarPattern(pattern, target string) bool {
	pIdx, tIdx := 0, 0
	starIdx, matchIdx := -1, 0
	for tIdx < len(target) {
		if pIdx < len(pattern) && pattern[pIdx] == target[tIdx] {
			pIdx++
			tIdx++
			continue
		}
		if pIdx < len(pattern) && pattern[pIdx] == '*' {
			starIdx = pIdx
			matchIdx = tIdx
			pIdx++
			continue
		}
		if starIdx != -1 {
			pIdx = starIdx + 1
			matchIdx++
			tIdx = matchIdx
			continue
		}
		return false
	}
	for pIdx < len(pattern) && pattern[pIdx] == '*' {
		pIdx++
	}
	return pIdx == len(pattern)
}

func selectFilteredConfigKeys(allKeys []string, filters []string, snap RuntimeConfigSnapshotDTO, overridesOnly bool) ([]string, error) {
	selected := allKeys
	if len(filters) > 0 {
		matchedSet := make(map[string]struct{}, len(allKeys))
		for _, f := range filters {
			matchedAny := false
			for _, k := range allKeys {
				if matchConfigFilter(f, k) {
					matchedSet[k] = struct{}{}
					matchedAny = true
				}
			}
			if !matchedAny {
				return nil, fmt.Errorf("%w: no config keys matched filter %q", ErrInvalidArgs, redactConfigArgError(f))
			}
		}
		selected = slices.Sorted(maps.Keys(matchedSet))
	}
	if !overridesOnly {
		return selected, nil
	}
	overridden := make([]string, 0, len(selected))
	for _, k := range selected {
		if isConfigKeyOverridden(k, snap) {
			overridden = append(overridden, k)
		}
	}
	return overridden, nil
}

func isConfigKeyOverridden(key string, snap RuntimeConfigSnapshotDTO) bool {
	if src := snap.Sources[key]; src != "" && src != "default" {
		return true
	}
	return slices.Contains(snap.DBOverrides, key) || slices.Contains(snap.RuntimeOverrides, key)
}

func filterConfigSnapshotDTO(snap RuntimeConfigSnapshotDTO, filters []string, overridesOnly bool) (RuntimeConfigSnapshotDTO, error) {
	flat := flattenConfigMap(snap.Config)
	allKeys := slices.Sorted(maps.Keys(flat))
	matchedKeys, err := selectFilteredConfigKeys(allKeys, filters, snap, overridesOnly)
	if err != nil {
		return RuntimeConfigSnapshotDTO{}, err
	}
	matchedSet := make(map[string]struct{}, len(matchedKeys))
	nestedCfg := make(map[string]any)
	sources := make(map[string]string, len(matchedKeys))
	for _, k := range matchedKeys {
		matchedSet[k] = struct{}{}
		insertNestedConfigValue(nestedCfg, k, flat[k])
		if src, ok := snap.Sources[k]; ok {
			sources[k] = src
		}
	}
	return RuntimeConfigSnapshotDTO{
		Config:           nestedCfg,
		Sources:          sources,
		DBOverrides:      filterStringListBySet(snap.DBOverrides, matchedSet),
		RuntimeOverrides: filterStringListBySet(snap.RuntimeOverrides, matchedSet),
		PendingFields:    filterStringListBySet(snap.PendingFields, matchedSet),
		BoundAddr:        snap.BoundAddr,
		ConfigFile:       snap.ConfigFile,
		HasRPCSecret:     snap.HasRPCSecret,
		Tier1Fields:      filterStringListBySet(snap.Tier1Fields, matchedSet),
		ReadOnlyFields:   filterStringListBySet(snap.ReadOnlyFields, matchedSet),
		PrivilegedFields: filterStringListBySet(snap.PrivilegedFields, matchedSet),
	}, nil
}

func insertNestedConfigValue(root map[string]any, dottedKey string, val any) {
	parts := strings.Split(dottedKey, ".")
	cur := root
	for i := 0; i < len(parts)-1; i++ {
		seg := parts[i]
		next, ok := cur[seg].(map[string]any)
		if !ok {
			next = make(map[string]any)
			cur[seg] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = val
}

func filterStringListBySet(items []string, keep map[string]struct{}) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := keep[item]; ok {
			out = append(out, item)
		}
	}
	return out
}

func RenderConfigSnapshot(
	w io.Writer,
	snap RuntimeConfigSnapshotDTO,
	filters []string,
	overridesOnly bool,
	styler termstyle.Styler,
) error {
	if w == nil {
		return nil
	}
	flat := flattenConfigMap(snap.Config)
	allKeys := slices.Sorted(maps.Keys(flat))
	keys, err := selectFilteredConfigKeys(allKeys, filters, snap, overridesOnly)
	if err != nil {
		return err
	}

	var b strings.Builder
	writeConfigSnapshotHeader(&b, snap, styler)

	if len(keys) == 0 {
		msg := "No matching configuration keys."
		if overridesOnly {
			msg = "No active configuration overrides."
		}
		fmt.Fprintf(&b, "%s\n", styler.Muted(msg))
		_, writeErr := io.WriteString(w, b.String())
		return writeErr
	}

	type row struct {
		key    string
		value  string
		source string
		flags  string
	}
	rows := make([]row, 0, len(keys))
	keyWidth := len("KEY")
	valWidth := len("VALUE")
	srcWidth := len("SOURCE")
	for _, k := range keys {
		valText := termstyle.StripANSI(formatConfigDisplayValue(k, flat[k]))
		srcText := termstyle.StripANSI(snap.Sources[k])
		if srcText == "" {
			srcText = "-"
		}
		flagText := formatConfigKeyFlags(k, snap)
		rows = append(rows, row{key: termstyle.StripANSI(k), value: valText, source: srcText, flags: flagText})
		if n := visibleWidth(rows[len(rows)-1].key); n > keyWidth {
			keyWidth = n
		}
		if n := min(visibleWidth(valText), maxConfigValueAlignWidth); n > valWidth {
			valWidth = n
		}
		if n := visibleWidth(srcText); n > srcWidth {
			srcWidth = n
		}
	}

	header := padRight("KEY", keyWidth) + "  " +
		padRight("VALUE", valWidth) + "  " +
		padRight("SOURCE", srcWidth) + "  FLAGS"
	b.WriteString(styler.Bold(header))
	b.WriteByte('\n')

	for _, r := range rows {
		b.WriteString(padRight(r.key, keyWidth))
		b.WriteString("  ")
		b.WriteString(padRight(r.value, valWidth))
		b.WriteString("  ")
		b.WriteString(padRight(styleConfigSource(r.source, styler), srcWidth))
		b.WriteString("  ")
		if r.flags == "-" {
			b.WriteString(styler.Muted("-"))
		} else {
			b.WriteString(r.flags)
		}
		b.WriteByte('\n')
	}

	_, writeErr := io.WriteString(w, b.String())
	return writeErr
}

func writeConfigSnapshotHeader(b *strings.Builder, snap RuntimeConfigSnapshotDTO, styler termstyle.Styler) {
	cfgFile := strings.TrimSpace(snap.ConfigFile)
	if cfgFile == "" {
		cfgFile = "(none)"
	} else {
		cfgFile = termstyle.StripANSI(redact.Text(cfgFile))
	}
	fmt.Fprintf(b, "%s  %s\n", styler.Muted("Config file:"), cfgFile)
	if addr := strings.TrimSpace(snap.BoundAddr); addr != "" {
		fmt.Fprintf(b, "%s  %s\n", styler.Muted("Bound addr: "), termstyle.StripANSI(redact.Text(addr)))
	}
	secretStatus := styler.Muted("disabled")
	if snap.HasRPCSecret {
		secretStatus = styler.Success("configured")
	}
	fmt.Fprintf(b, "%s  %s\n", styler.Muted("RPC secret: "), secretStatus)
	overridesSummary := fmt.Sprintf("%d db, %d runtime", len(snap.DBOverrides), len(snap.RuntimeOverrides))
	if len(snap.PendingFields) > 0 {
		overridesSummary += fmt.Sprintf(", %d pending", len(snap.PendingFields))
	}
	fmt.Fprintf(b, "%s  %s\n\n", styler.Muted("Overrides:  "), overridesSummary)
}

func styleConfigSource(src string, styler termstyle.Styler) string {
	switch src {
	case "default", "-":
		return styler.Muted(src)
	case "yaml":
		return styler.Info(src)
	case "db":
		return styler.Success(src)
	case "env", "cli":
		return styler.Warn(src)
	case "runtime":
		return styler.Accent(src)
	default:
		return src
	}
}

func formatConfigKeyFlags(key string, snap RuntimeConfigSnapshotDTO) string {
	var flags []string
	if slices.Contains(snap.DBOverrides, key) {
		flags = append(flags, "db-override")
	}
	if slices.Contains(snap.RuntimeOverrides, key) {
		flags = append(flags, "runtime-override")
	}
	if slices.Contains(snap.PendingFields, key) {
		flags = append(flags, "pending")
	}
	if slices.Contains(snap.ReadOnlyFields, key) {
		flags = append(flags, "read-only")
	}
	if slices.Contains(snap.Tier1Fields, key) {
		flags = append(flags, "tier1")
	}
	if slices.Contains(snap.PrivilegedFields, key) {
		flags = append(flags, "privileged")
	}
	if len(flags) == 0 {
		return "-"
	}
	return strings.Join(flags, ",")
}

func RenderConfigReloadResult(w io.Writer, res ReloadResultDTO, styler termstyle.Styler) error {
	return renderConfigMutationResult(w, "Reloaded", res, styler)
}

func renderConfigMutationResult(w io.Writer, actionVerb string, res ReloadResultDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	switch {
	case res.Unchanged && !res.Reloaded && len(res.Applied) == 0 && len(res.DeferredUntilIdle) == 0 && len(res.RequiresRestart) == 0:
		fmt.Fprintf(&b, "%s\n", styler.Muted("Unchanged"))
	case res.Reloaded || len(res.Applied) > 0 || len(res.DeferredUntilIdle) > 0:
		fmt.Fprintf(&b, "%s\n", styler.Success(actionVerb))
	case len(res.RequiresRestart) > 0:
		fmt.Fprintf(&b, "%s\n", styler.Warn("Restart required"))
	default:
		fmt.Fprintf(&b, "%s\n", styler.Muted("Unchanged"))
	}
	if len(res.Applied) > 0 {
		fmt.Fprintf(&b, "%s %s\n", styler.Bold("Applied:"), termstyle.StripANSI(strings.Join(res.Applied, ", ")))
	}
	if len(res.DeferredUntilIdle) > 0 {
		fmt.Fprintf(&b, "%s %s\n", styler.Warn("Deferred until idle:"), termstyle.StripANSI(strings.Join(res.DeferredUntilIdle, ", ")))
	}
	if len(res.RequiresRestart) > 0 {
		fmt.Fprintf(&b, "%s %s\n", styler.Warn("Requires restart:"), termstyle.StripANSI(strings.Join(res.RequiresRestart, ", ")))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func filterGlobalOptionsMap(opts map[string]any, filters []string) (map[string]any, error) {
	if len(filters) == 0 {
		out := make(map[string]any, len(opts))
		maps.Copy(out, opts)
		return out, nil
	}
	out := make(map[string]any, len(filters))
	for _, f := range filters {
		norm := normalizeGlobalOptionKey(f)
		matchedAny := false
		for k, v := range opts {
			if k == f || k == norm || normalizeGlobalOptionKey(k) == norm {
				out[k] = v
				matchedAny = true
			}
		}
		if !matchedAny {
			return nil, fmt.Errorf("%w: no global option matched %q", ErrInvalidArgs, redactConfigArgError(f))
		}
	}
	return out, nil
}

func RenderGlobalOptions(w io.Writer, opts map[string]any, filters []string, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	filtered, err := filterGlobalOptionsMap(opts, filters)
	if err != nil {
		return err
	}
	if len(filtered) == 0 {
		_, writeErr := fmt.Fprintln(w, styler.Muted("No global options configured."))
		return writeErr
	}
	keys := slices.Sorted(maps.Keys(filtered))
	optWidth := len("OPTION")
	cleanKeys := make([]string, len(keys))
	for i, k := range keys {
		cleanKeys[i] = termstyle.StripANSI(k)
		if n := visibleWidth(cleanKeys[i]); n > optWidth {
			optWidth = n
		}
	}
	var b strings.Builder
	b.WriteString(styler.Bold(padRight("OPTION", optWidth) + "  VALUE"))
	b.WriteByte('\n')
	for i, k := range keys {
		b.WriteString(padRight(cleanKeys[i], optWidth))
		b.WriteString("  ")
		b.WriteString(termstyle.StripANSI(formatGlobalOptionDisplayValue(k, filtered[k])))
		b.WriteByte('\n')
	}
	_, writeErr := io.WriteString(w, b.String())
	return writeErr
}

func renderGlobalOptionsUpdated(w io.Writer, updated map[string]any, setKeys []string, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	subset := make(map[string]any, len(setKeys))
	for _, k := range setKeys {
		norm := normalizeGlobalOptionKey(k)
		if v, ok := updated[norm]; ok {
			subset[norm] = v
		} else if v, ok := updated[k]; ok {
			subset[k] = v
		}
	}
	if _, err := fmt.Fprintf(w, "%s\n", styler.Success("Updated global options")); err != nil {
		return err
	}
	if len(subset) == 0 {
		return nil
	}
	return RenderGlobalOptions(w, subset, nil, styler)
}

func formatConfigDisplayValue(key string, val any) string {
	if isScalarRuntimeSecretKey(key) {
		return formatRedactedStringVal(val, func(string) string { return redact.Placeholder })
	}
	switch key {
	case "proxy.all_proxy":
		return formatRedactedStringVal(val, redact.ProxyURL)
	case "network.doh_url":
		return formatRedactedStringVal(val, redact.URL)
	case "bt.tracker_subscribe_urls", "bt.anti_leech.rule_subscribe_urls":
		return formatRedactedURLSliceVal(val)
	case "proxy.rules":
		return marshalCompactDisplay(redactProxyRulesForDisplay(val))
	case "hooks.webhooks":
		return marshalCompactDisplay(redactWebhooksForDisplay(val))
	default:
		return formatGenericDisplayValue(val)
	}
}

func formatRedactedStringVal(val any, fn func(string) string) string {
	s, ok := val.(string)
	if !ok {
		return formatGenericDisplayValue(val)
	}
	if s == "" {
		return `""`
	}
	return fn(s)
}

func formatRedactedURLSliceVal(val any) string {
	urls, ok := extractStringSlice(val)
	if !ok {
		return formatGenericDisplayValue(val)
	}
	redacted := make([]string, len(urls))
	for i, u := range urls {
		redacted[i] = redact.URL(u)
	}
	return marshalCompactDisplay(redacted)
}

func redactProxyRulesForDisplay(val any) any {
	items, ok := val.([]any)
	if !ok {
		return val
	}
	out := make([]any, len(items))
	for i, elem := range items {
		m, ok := elem.(map[string]any)
		if !ok {
			out[i] = elem
			continue
		}
		cp := maps.Clone(m)
		if rawURL, ok := cp["proxy_url"].(string); ok && rawURL != "" {
			cp["proxy_url"] = redact.ProxyURL(rawURL)
		}
		out[i] = cp
	}
	return out
}

func redactWebhooksForDisplay(val any) any {
	items, ok := val.([]any)
	if !ok {
		return val
	}
	out := make([]any, len(items))
	for i, elem := range items {
		m, ok := elem.(map[string]any)
		if !ok {
			out[i] = elem
			continue
		}
		cp := maps.Clone(m)
		if sec, ok := cp["secret"].(string); ok && sec != "" {
			cp["secret"] = redact.Placeholder
		}
		if rawURL, ok := cp["url"].(string); ok && rawURL != "" {
			cp["url"] = redact.URL(rawURL)
		}
		if hdrs, ok := cp["headers"].(map[string]any); ok {
			redactedHdrs := make(map[string]any, len(hdrs))
			for hk, hv := range hdrs {
				if s, isStr := hv.(string); isStr {
					redactedHdrs[hk] = redact.HeaderValue(hk, s)
				} else if redact.IsSensitiveHeader(hk) {
					redactedHdrs[hk] = redact.Placeholder
				} else {
					redactedHdrs[hk] = hv
				}
			}
			cp["headers"] = redactedHdrs
		}
		out[i] = cp
	}
	return out
}

func formatGlobalOptionDisplayValue(key string, val any) string {
	norm := normalizeGlobalOptionKey(key)
	switch norm {
	case option.KeyAllProxy:
		if s, ok := val.(string); ok {
			if s == "" {
				return `""`
			}
			return redact.ProxyURL(s)
		}
	case option.KeyReferer:
		if s, ok := val.(string); ok {
			if s == "" {
				return `""`
			}
			return redact.URL(s)
		}
	case option.KeyHeader:
		if lines, ok := extractStringSlice(val); ok {
			return marshalCompactDisplay(redact.HeaderSlice(lines))
		}
	default:
		if isSensitiveGlobalOptionKey(norm) {
			if s, ok := val.(string); ok && s == "" {
				return `""`
			}
			return redact.Placeholder
		}
	}
	return formatGenericDisplayValue(val)
}

func formatGenericDisplayValue(val any) string {
	switch v := val.(type) {
	case nil:
		return ""
	case string:
		if v == "" {
			return `""`
		}
		return redact.Text(v)
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case json.Number:
		return v.String()
	default:
		return redact.Text(marshalCompactDisplay(v))
	}
}

func extractStringSlice(val any) ([]string, bool) {
	switch s := val.(type) {
	case []string:
		return s, true
	case []any:
		out := make([]string, 0, len(s))
		for _, elem := range s {
			str, ok := elem.(string)
			if !ok {
				return nil, false
			}
			out = append(out, str)
		}
		return out, true
	default:
		return nil, false
	}
}

func marshalCompactDisplay(v any) string {
	raw, err := jsonv2.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(raw)
}
