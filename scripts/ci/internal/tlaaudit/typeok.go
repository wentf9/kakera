package tlaaudit

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

type tightBound struct {
	subject string
	bound   string // "1" or constant name
	kind    string // "range" or "len"
	rawExpr string
	line    int
}

// CheckTypeOKShadowing implements TLA-06: rejects tight TypeOK upper bounds (0..1, 0..Cap,
// Len(q) <= Cap) that shadow a safety INVARIANT checking the same upper bound on the same
// variable/field, excluding pure model fuel counters and honoring audit:allow-typeok-bound.
func CheckTypeOKShadowing(modName, tlaRaw string, safetyInvs []string, ops map[string]string) []string {
	bounds := extractTypeOKTightBounds(tlaRaw)
	if len(bounds) == 0 {
		return nil
	}
	invOrder := slices.Clone(safetyInvs)
	slices.Sort(invOrder)

	var errs []string
	for _, b := range bounds {
		if isFuelUpperBound(b.bound) {
			continue
		}
		for _, invName := range invOrder {
			if invName == "TypeOK" {
				continue
			}
			body := ops[invName]
			if body == "" {
				continue
			}
			if invariantChecksUpperBound(body, b) {
				errs = append(errs, fmt.Sprintf(
					"TLA-06 (%s:TypeOK:%d): tight TypeOK bound %q shadows safety invariant %s (relax TypeOK upper bound to %s + 1 or exempt with audit:allow-typeok-bound)",
					modName, b.line, b.rawExpr, invName, b.bound,
				))
				break
			}
		}
	}
	return errs
}

func isFuelUpperBound(bound string) bool {
	switch bound {
	case "MaxFaults", "MaxCrashes", "MaxStep6Faults", "MaxRepoFails", "MaxTries",
		"MaxIncompleteFlushes", "MaxOps", "MaxPumpSeq", "MaxDirectSeq",
		"MaxSeq", "MaxLatch", "MaxMirrorGen", "TotalBlocks":
		return true
	default:
		return false
	}
}

func extractTypeOKTightBounds(tlaRaw string) []tightBound {
	opDefRE := regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(?:\([^)]*\))?\s*==`)
	secEndRE := regexp.MustCompile(`^(?:====+|----+)$`)
	allowRE := regexp.MustCompile(`\baudit:allow-typeok-bound\s*\(([^()]+)\)`)
	btRE := regexp.MustCompile("`[^`]*`")
	inRangeRE := regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\s*\\in\s*0\.\.(1|[A-Za-z_][A-Za-z0-9_]*)\b(\s*\+)?`)
	recFieldRE := regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\s*:\s*0\.\.(1|[A-Za-z_][A-Za-z0-9_]*)\b(\s*\+)?`)
	lenCapRE := regexp.MustCompile(`\bLen\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)\s*<=\s*(1|[A-Za-z_][A-Za-z0-9_]*)\b(\s*\+)?`)

	lines := strings.Split(strings.ReplaceAll(tlaRaw, "\r\n", "\n"), "\n")
	inTypeOK, depth, prevAllow := false, 0, false
	var out []tightBound
	for i, raw := range lines {
		var code, cmt string
		code, cmt, depth = scanCodeAndComment(raw, depth)
		cmtClean := btRE.ReplaceAllString(cmt, "")
		lineAllow := hasAllowReason(allowRE, cmtClean)
		trimmed := strings.TrimSpace(code)

		if secEndRE.MatchString(trimmed) {
			inTypeOK, prevAllow = false, false
			continue
		}
		if m := opDefRE.FindStringSubmatch(code); m != nil {
			inTypeOK = m[1] == "TypeOK"
		}
		if !inTypeOK {
			prevAllow = false
			continue
		}
		exempt := lineAllow || prevAllow
		if trimmed != "" {
			if !exempt {
				out = appendTightMatches(out, i+1, code, "range", inRangeRE)
				out = appendTightMatches(out, i+1, code, "range", recFieldRE)
				out = appendTightMatches(out, i+1, code, "len", lenCapRE)
			}
			prevAllow = false
		} else if lineAllow {
			prevAllow = true
		} else if strings.TrimSpace(raw) == "" {
			prevAllow = false
		}
	}
	return out
}

func hasAllowReason(re *regexp.Regexp, cmt string) bool {
	m := re.FindStringSubmatch(cmt)
	return m != nil && strings.TrimSpace(m[1]) != ""
}

func appendTightMatches(out []tightBound, ln int, code, kind string, re *regexp.Regexp) []tightBound {
	for _, m := range re.FindAllStringSubmatch(code, -1) {
		if strings.TrimSpace(m[3]) != "" {
			continue
		}
		out = append(out, tightBound{
			subject: m[1],
			bound:   m[2],
			kind:    kind,
			rawExpr: strings.TrimSpace(m[0]),
			line:    ln,
		})
	}
	return out
}

func invariantChecksUpperBound(invBody string, b tightBound) bool {
	subj := regexp.QuoteMeta(b.subject)
	bnd := regexp.QuoteMeta(b.bound)
	if b.kind == "len" {
		re := regexp.MustCompile(`\bLen\(\s*` + subj + `\s*\)\s*<=\s*` + bnd + `\b`)
		return re.MatchString(invBody)
	}
	// Match flat `subj`, record field `x.subj`, or indexed `subj[...]` bounded by <= bound (or < 2 when bound == "1").
	target := `(?:[A-Za-z_][A-Za-z0-9_]*\.)?` + subj + `(?:\[[^\]]+\])?`
	if b.bound == "1" {
		re := regexp.MustCompile(`\b` + target + `\s*(?:<=\s*1|<\s*2)\b`)
		return re.MatchString(invBody)
	}
	re := regexp.MustCompile(`\b` + target + `\s*<=\s*` + bnd + `\b`)
	return re.MatchString(invBody)
}
