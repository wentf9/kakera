package automation

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const preflightSampleBypassNote = " (bypassed by offline sample_response, but required for live runs)"

type preflightWarningCollector struct {
	warnings []RelocateTestPreflightWarning
	omitted  int
}

func (p *preflightWarningCollector) add(code string, locIdx int, loc *CompiledRelocateLocator, detail string) {
	if len(p.warnings) >= MaxRelocateNDJSONWarnings {
		p.omitted++
		return
	}
	clean := redact.Text(detail)
	if loc != nil {
		clean = loc.scrubSecrets(detail)
	}
	p.warnings = append(p.warnings, RelocateTestPreflightWarning{Code: code, LocatorIndex: locIdx, Detail: clean})
}

func (p *preflightWarningCollector) finalize() []RelocateTestPreflightWarning {
	if p.omitted > 0 {
		p.warnings = append(p.warnings, RelocateTestPreflightWarning{
			Code:         RelocatePreflightTruncated,
			LocatorIndex: -1,
			Detail:       fmt.Sprintf("... (%d more preflight warnings omitted)", p.omitted),
		})
	}
	return p.warnings
}

type preflightPathProbe struct {
	code   string
	reason string
}

// runDiagPreflight runs read-only, vendor-neutral configuration checks for TestRule
// independently of whether any tasks currently match the rule.
func (c *RelocateController) runDiagPreflight(ctx context.Context, rule *CompiledRelocateRule, hasSample bool) ([]RelocateTestPreflightWarning, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var col preflightWarningCollector
	checkPreflightPathOverlaps(rule, &col)
	if err := checkPreflightLocalPaths(ctx, c.fs, rule, hasSample, c.maxResponseBytes, &col); err != nil {
		return nil, err
	}
	checkPreflightEnvVars(c.env, rule, hasSample, &col)
	checkPreflightVerifyPolicy(rule, c.effectiveSettleDelay(rule), &col)
	return col.finalize(), nil
}

func checkPreflightPathOverlaps(rule *CompiledRelocateRule, col *preflightWarningCollector) {
	if len(rule.Match.SourcePrefixes) == 0 {
		return
	}
	for i := range rule.Locators {
		loc := &rule.Locators[i]
		for _, target := range preflightLocatorTargetRoots(loc) {
			if WithinRelocatePrefixes(target, rule.Match.SourcePrefixes) {
				col.add(RelocatePreflightSourceTargetOverlap, i, loc,
					fmt.Sprintf("%s target root %q lies within match.source_prefixes and will always be rejected by Stage 4 boundary checks", loc.Kind, target))
				continue
			}
			if loc.Kind != RelocateLocatorLocalScan {
				continue
			}
			for _, src := range rule.Match.SourcePrefixes {
				if !WithinRelocatePrefixes(src, []string{target}) || SameRelocateLocalDir(src, target) ||
					relocateScanIgnoresRelativePath(target, src, loc.IgnoreDirs, rule.Flavor) {
					continue
				}
				col.add(RelocatePreflightScanRootContainsSource, i, loc,
					fmt.Sprintf("local_scan root %q contains match.source_prefix %q (not excluded by ignore_dirs); candidates under source_prefix will be skipped", target, src))
			}
		}
	}
}

func preflightLocatorTargetRoots(loc *CompiledRelocateLocator) []string {
	targets := slices.Clone(loc.AllowedRoots)
	if loc.Kind == RelocateLocatorPathRewrite && loc.ToPrefix != "" {
		targets = dedupeLocalDirs(append(targets, loc.ToPrefix))
	}
	return targets
}

func relocateScanIgnoresRelativePath(root, src string, ignoreDirs []string, flavor pathalg.LocalPathFlavor) bool {
	if len(ignoreDirs) == 0 {
		return false
	}
	rootKey, srcKey := RelocateDirKey(root), RelocateDirKey(src)
	if rootKey == "" || srcKey == "" {
		return false
	}
	rel, ok := strings.CutPrefix(srcKey, strings.TrimSuffix(rootKey, "/")+"/")
	if !ok || rel == "" {
		return false
	}
	ignoreSet := make(map[string]struct{}, len(ignoreDirs))
	for _, d := range ignoreDirs {
		ignoreSet[relocateSegmentKey(d, flavor)] = struct{}{}
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if _, ignored := ignoreSet[seg]; ignored {
			return true
		}
	}
	return false
}

func checkPreflightLocalPaths(
	ctx context.Context, rfs RelocateFS, rule *CompiledRelocateRule,
	hasSample bool, defaultMaxRespBytes int64, col *preflightWarningCollector,
) error {
	dirCache := make(map[string]preflightPathProbe)
	probeDir := func(raw string) (preflightPathProbe, error) {
		if err := ctx.Err(); err != nil {
			return preflightPathProbe{}, err
		}
		key := RelocateDirKey(raw)
		if cached, ok := dirCache[key]; ok {
			return cached, nil
		}
		probe := probePreflightDir(rfs, raw, rule.Flavor)
		dirCache[key] = probe
		return probe, nil
	}
	for _, src := range rule.Match.SourcePrefixes {
		probe, err := probeDir(src)
		if err != nil {
			return err
		}
		if probe.code != "" {
			col.add(probe.code, -1, nil, formatPreflightPathDetail("match.source_prefixes", src, probe.reason, false))
		}
	}
	for i := range rule.Locators {
		if err := checkPreflightLocatorPaths(ctx, rfs, rule.Flavor, i, &rule.Locators[i], hasSample, defaultMaxRespBytes, probeDir, col); err != nil {
			return err
		}
	}
	return nil
}

func checkPreflightLocatorPaths(
	ctx context.Context, rfs RelocateFS, flavor pathalg.LocalPathFlavor,
	locIdx int, loc *CompiledRelocateLocator, hasSample bool, defaultMaxRespBytes int64,
	probeDir func(string) (preflightPathProbe, error), col *preflightWarningCollector,
) error {
	label := loc.Kind.String() + " target root"
	if loc.Kind == RelocateLocatorLocalScan {
		label = "local_scan.roots"
	}
	for _, target := range preflightLocatorTargetRoots(loc) {
		probe, err := probeDir(target)
		if err != nil {
			return err
		}
		if probe.code != "" {
			col.add(probe.code, locIdx, loc, formatPreflightPathDetail(label, target, probe.reason, false))
		}
	}
	if loc.Kind != RelocateLocatorFileJSON {
		return nil
	}
	maxBytes := loc.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxRespBytes
	}
	probe, err := probePreflightFile(ctx, rfs, loc.FilePath, flavor, maxBytes)
	if err != nil {
		return err
	}
	if probe.code != "" {
		col.add(probe.code, locIdx, loc, formatPreflightPathDetail("file_json.path", loc.FilePath, probe.reason, hasSample))
	}
	return nil
}

func probePreflightDir(rfs RelocateFS, raw string, flavor pathalg.LocalPathFlavor) preflightPathProbe {
	dir, err := ParseRelocateLocalDir(raw, flavor)
	if err != nil {
		return preflightPathProbe{code: RelocatePreflightPathNotAccessible, reason: "invalid_dir"}
	}
	rofs, closer, err := rfs.OpenReadOnlyFS(dir)
	if err != nil {
		return classifyPreflightFSErr(err)
	}
	var probeErr error
	if f, openErr := rofs.Open("."); openErr != nil {
		probeErr = openErr
	} else if closeErr := f.Close(); closeErr != nil {
		probeErr = closeErr
	}
	if closeErr := closer.Close(); closeErr != nil && probeErr == nil {
		probeErr = closeErr
	}
	return classifyPreflightFSErr(probeErr)
}

func probePreflightFile(ctx context.Context, rfs RelocateFS, filePath string, flavor pathalg.LocalPathFlavor, maxBytes int64) (preflightPathProbe, error) {
	if err := ctx.Err(); err != nil {
		return preflightPathProbe{}, err
	}
	parentDir, baseDest, err := splitRelocateFileParentAndBase(filePath, flavor)
	if err != nil {
		return preflightPathProbe{code: RelocatePreflightPathNotAccessible, reason: "invalid_file_path"}, nil
	}
	var probe preflightPathProbe
	err = rfs.WithRoot(parentDir, func(root ports.RootHandle) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		probe = probePreflightFileInRoot(root, baseDest, maxBytes)
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return preflightPathProbe{}, ctx.Err()
		}
		return classifyPreflightFSErr(err), nil
	}
	return probe, nil
}

func probePreflightFileInRoot(root ports.RootHandle, baseDest pathalg.LocalRootedDest, maxBytes int64) preflightPathProbe {
	fi, err := root.Lstat(baseDest)
	if err != nil {
		return classifyPreflightFSErr(err)
	}
	if fi.IsSymlink {
		return preflightPathProbe{code: RelocatePreflightPathNotAccessible, reason: "symlink_or_escape"}
	}
	if fi.IsDir || !fi.Mode.IsRegular() {
		return preflightPathProbe{code: RelocatePreflightPathNotAccessible, reason: "not_regular_file"}
	}
	if maxBytes > 0 && fi.Size > maxBytes {
		return preflightPathProbe{code: RelocatePreflightFileTooLarge, reason: fmt.Sprintf("file size %d exceeds max_bytes %d", fi.Size, maxBytes)}
	}
	rc, err := root.OpenRead(baseDest)
	if err != nil {
		return classifyPreflightFSErr(err)
	}
	return classifyPreflightFSErr(rc.Close())
}

func classifyPreflightFSErr(err error) preflightPathProbe {
	if err == nil {
		return preflightPathProbe{}
	}
	if kind, ok := classifyRelocateCandidateFSErr(err); ok {
		switch kind {
		case "not_found":
			return preflightPathProbe{code: RelocatePreflightPathNotFound, reason: kind}
		case "permission_denied":
			return preflightPathProbe{code: RelocatePreflightPathNotReadable, reason: kind}
		default:
			return preflightPathProbe{code: RelocatePreflightPathNotAccessible, reason: kind}
		}
	}
	return preflightPathProbe{code: RelocatePreflightPathNotAccessible, reason: redact.Error(err)}
}

func formatPreflightPathDetail(label, pathStr, reason string, bypassedBySample bool) string {
	note := ""
	if bypassedBySample {
		note = preflightSampleBypassNote
	}
	return fmt.Sprintf("%s %q is unavailable in this runtime (%s)%s", label, pathStr, reason, note)
}

func checkPreflightEnvVars(env ports.EnvPort, rule *CompiledRelocateRule, hasSample bool, col *preflightWarningCollector) {
	for i := range rule.Locators {
		loc := &rule.Locators[i]
		if loc.Kind != RelocateLocatorHTTPJSON {
			continue
		}
		checkPreflightEnvMap(env, i, loc, "header_env", loc.HeaderEnv, hasSample, col)
		checkPreflightEnvMap(env, i, loc, "query_env", loc.QueryEnv, hasSample, col)
	}
}

func checkPreflightEnvMap(
	env ports.EnvPort, locIdx int, loc *CompiledRelocateLocator,
	field string, envMap map[string]string, hasSample bool, col *preflightWarningCollector,
) {
	note := ""
	if hasSample {
		note = preflightSampleBypassNote
	}
	for _, key := range slices.Sorted(maps.Keys(envMap)) {
		envName := envMap[key]
		if box, exists := loc.envSecrets[envName]; exists && box.IsValid() && box.Len() > 0 {
			continue
		}
		code, reason := RelocatePreflightEnvVarUnset, "is unset or empty in the server process environment"
		if env != nil {
			if val, ok := env.LookupEnv(envName); ok && hasASCIIControlChar(val) {
				code, reason = RelocatePreflightEnvVarInvalid, "contains invalid ASCII control characters in the server process environment"
			}
		}
		col.add(code, locIdx, loc, fmt.Sprintf("%s[%q] references %s, which %s%s", field, key, envName, reason, note))
	}
}

func checkPreflightVerifyPolicy(rule *CompiledRelocateRule, effSettle time.Duration, col *preflightWarningCollector) {
	var nonBT []string
	for _, p := range rule.Match.Protocols {
		if p != task.ProtocolBitTorrent {
			nonBT = append(nonBT, p.String())
		}
	}
	if effSettle == 0 {
		switch rule.VerifyMode {
		case RelocateVerifyModeSize:
			col.add(RelocatePreflightSizeVerifyZeroSettle, -1, nil,
				`verify_mode "size" with effective settle_delay 0s cannot detect preallocated or in-progress copies; consider setting settle_delay > 0s`)
		case RelocateVerifyModeAuto:
			if len(nonBT) > 0 {
				col.add(RelocatePreflightSizeVerifyZeroSettle, -1, nil,
					fmt.Sprintf(`verify_mode "auto" degrades to size-only for non-BT protocols (%s) while effective settle_delay is 0s; consider setting settle_delay > 0s`, strings.Join(nonBT, ", ")))
			}
		case RelocateVerifyModeQuickHash, RelocateVerifyModeFullHash, RelocateVerifyModeInvalid:
		}
	}
	if (rule.VerifyMode == RelocateVerifyModeQuickHash || rule.VerifyMode == RelocateVerifyModeFullHash) && len(nonBT) > 0 {
		col.add(RelocatePreflightHashVerifyNonBT, -1, nil,
			fmt.Sprintf("verify_mode %q requires BitTorrent piece hashes and will fail closed for non-BT protocols (%s)", rule.VerifyMode, strings.Join(nonBT, ", ")))
	}
}
