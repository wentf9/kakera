package bt

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"net/netip"
	"strings"
)

const (
	maxAntiLeechRuleBodyBytes       = 4 << 20
	maxSubscribedCIDRs              = 65_536
	maxSubscribedPeerIDPatterns     = 2_048
	maxSubscribedClientNamePatterns = 2_048
	subscribedRulePrefix            = "sub:"
)

type parsedExternalRuleset struct {
	intervals           []ipInterval
	peerIDs             []string
	clientNames         []string
	compiledPeerIDs     []compiledPattern
	compiledClientNames []compiledPattern
	skipped             int
}

type compiledSubscribedRules struct {
	cidrs              *compiledCIDRSet
	cidrCount          int
	blockedPeerIDs     []compiledPattern
	blockedClientNames []compiledPattern
}

func (r *compiledSubscribedRules) matchesBlockedAddr(addr netip.Addr) bool {
	return r != nil && r.cidrs != nil && r.cidrs.contains(addr)
}

func (r *compiledSubscribedRules) matchPeerID(rawPeerID [20]byte) (bool, string) {
	if r == nil || rawPeerID == ([20]byte{}) {
		return false, ""
	}
	for _, p := range r.blockedPeerIDs {
		if p.matchPeerID(rawPeerID) {
			return true, subscribedRulePrefix + p.raw
		}
	}
	return false, ""
}

func (r *compiledSubscribedRules) matchClientName(clientName string) (bool, string) {
	if r == nil || clientName == "" {
		return false, ""
	}
	lower := strings.ToLower(clientName)
	for _, p := range r.blockedClientNames {
		if p.matchClientName(clientName, lower) {
			return true, subscribedRulePrefix + p.raw
		}
	}
	return false, ""
}

func compileSubscribedRulesets(sets []parsedExternalRuleset) *compiledSubscribedRules {
	seenIntervals := make(map[ipInterval]struct{})
	seenPeerIDs, seenClients := make(map[string]struct{}), make(map[string]struct{})
	var intervals []ipInterval
	var peerIDs, clientNames []compiledPattern
	for _, set := range sets {
		intervals = appendUnique(intervals, seenIntervals, set.intervals, maxSubscribedCIDRs, func(v ipInterval) ipInterval { return v })
		peerIDs = appendUnique(peerIDs, seenPeerIDs, set.compiledPeerIDs, maxSubscribedPeerIDPatterns, func(p compiledPattern) string { return p.raw })
		clientNames = appendUnique(clientNames, seenClients, set.compiledClientNames, maxSubscribedClientNamePatterns, func(p compiledPattern) string { return p.raw })
	}
	cidrs := buildCompiledCIDRSet(intervals)
	return &compiledSubscribedRules{cidrs: cidrs, cidrCount: cidrs.count(), blockedPeerIDs: peerIDs, blockedClientNames: clientNames}
}

func appendUnique[T any, K comparable](dst []T, seen map[K]struct{}, src []T, limit int, key func(T) K) []T {
	for _, item := range src {
		if len(dst) >= limit {
			break
		}
		builderInsert(&seen, &dst, key(item), item, limit, nil)
	}
	return dst
}

type externalRulesetBuilder struct {
	out           parsedExternalRuleset
	seenIntervals map[ipInterval]struct{}
	seenPeerIDs   map[string]struct{}
	seenClients   map[string]struct{}
}

func builderInsert[K comparable, V any](seen *map[K]struct{}, dst *[]V, key K, val V, limit int, skipped *int) bool {
	if *seen == nil {
		*seen = make(map[K]struct{})
	}
	if _, dup := (*seen)[key]; dup {
		return false
	}
	if len(*dst) >= limit {
		if skipped != nil {
			*skipped++
		}
		return false
	}
	(*seen)[key] = struct{}{}
	*dst = append(*dst, val)
	return true
}

func (b *externalRulesetBuilder) addIPRange(raw string) {
	iv, err := parseExternalIPRange(raw)
	if err != nil {
		b.out.skipped++
		return
	}
	builderInsert(&b.seenIntervals, &b.out.intervals, iv, iv, maxSubscribedCIDRs, &b.out.skipped)
}

func (b *externalRulesetBuilder) addPattern(raw string, isClient bool) {
	pat, err := compileSinglePattern(raw, isClient)
	if err != nil {
		b.out.skipped++
		return
	}
	seen, names, pats, limit := &b.seenPeerIDs, &b.out.peerIDs, &b.out.compiledPeerIDs, maxSubscribedPeerIDPatterns
	if isClient {
		seen, names, pats, limit = &b.seenClients, &b.out.clientNames, &b.out.compiledClientNames, maxSubscribedClientNamePatterns
	}
	if builderInsert(seen, pats, pat.raw, pat, limit, &b.out.skipped) {
		*names = append(*names, pat.raw)
	}
}

func parseExternalAntiLeechRuleset(r io.Reader) (parsedExternalRuleset, error) {
	if r == nil {
		return parsedExternalRuleset{}, errInvalidExternalRange("nil ruleset reader")
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxAntiLeechRuleBodyBytes+1))
	if err != nil {
		return parsedExternalRuleset{}, err
	}
	if len(raw) > maxAntiLeechRuleBodyBytes {
		return parsedExternalRuleset{}, errInvalidExternalRange("external anti-leech ruleset exceeds 4 MiB limit")
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if bytes.IndexByte(raw, 0) >= 0 {
		return parsedExternalRuleset{}, errInvalidExternalRange("external anti-leech ruleset contains NUL byte")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return parsedExternalRuleset{}, nil
	}
	head := strings.ToLower(string(trimmed[:min(len(trimmed), 16)]))
	for _, marker := range []string{"<!doctype", "<html", "<head", "<body"} {
		if strings.HasPrefix(head, marker) {
			return parsedExternalRuleset{}, errInvalidExternalRange("unexpected HTML response for anti-leech ruleset")
		}
	}
	if trimmed[0] == '{' {
		return parseExternalJSONRuleset(trimmed)
	}
	return parseExternalTextRuleset(raw)
}

func parseExternalJSONRuleset(raw []byte) (parsedExternalRuleset, error) {
	var obj map[string]jsontext.Value
	if err := jsonv2.Unmarshal(raw, &obj); err != nil || obj == nil {
		return parsedExternalRuleset{}, errInvalidExternalRange("invalid external ruleset JSON")
	}
	if rawVer, ok := obj["version"]; ok {
		var ver int
		if rawVer.Kind() != '0' || jsonv2.Unmarshal(rawVer, &ver) != nil || (ver != 0 && ver != 1) {
			return parsedExternalRuleset{}, errInvalidExternalRange("unsupported external ruleset version")
		}
	}
	var b externalRulesetBuilder
	recognized, totalInputs := 0, 0
	for _, f := range []struct {
		key string
		add func(string)
	}{
		{"blocked_cidrs", b.addIPRange},
		{"blocked_peer_ids", func(s string) { b.addPattern(s, false) }},
		{"blocked_client_names", func(s string) { b.addPattern(s, true) }},
	} {
		val, ok := obj[f.key]
		if !ok {
			continue
		}
		recognized++
		var items []string
		if val.Kind() != '[' || jsonv2.Unmarshal(val, &items) != nil {
			return parsedExternalRuleset{}, errInvalidExternalRange("external ruleset list field must be a JSON string array")
		}
		totalInputs += len(items)
		for _, item := range items {
			f.add(item)
		}
	}
	if recognized == 0 || (totalInputs > 0 && len(b.out.intervals)+len(b.out.compiledPeerIDs)+len(b.out.compiledClientNames) == 0) {
		return parsedExternalRuleset{}, errInvalidExternalRange("external JSON ruleset missing valid blocklist entries")
	}
	return b.out, nil
}

func parseExternalTextRuleset(raw []byte) (parsedExternalRuleset, error) {
	var b externalRulesetBuilder
	nonCommentLines := 0
	for rawLine := range strings.SplitSeq(string(raw), "\n") {
		line := strings.Trim(strings.TrimSuffix(rawLine, "\r"), " \t")
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "//") {
			continue
		}
		nonCommentLines++
		parseExternalTextLine(&b, line)
	}
	if nonCommentLines > 0 && len(b.out.intervals)+len(b.out.compiledPeerIDs)+len(b.out.compiledClientNames) == 0 {
		return parsedExternalRuleset{}, errInvalidExternalRange("external text ruleset contained no valid rules")
	}
	return b.out, nil
}

func parseExternalTextLine(b *externalRulesetBuilder, line string) {
	if prefix, rest, ok := strings.Cut(line, ":"); ok {
		switch strings.ToLower(prefix) {
		case "peer_id":
			b.addPattern(strings.Trim(rest, " \t"), false)
			return
		case "client_name", "client":
			b.addPattern(strings.Trim(rest, " \t"), true)
			return
		case "cidr", "ip":
			b.addIPRange(stripInlineHashComment(rest))
			return
		}
	}
	b.addIPRange(stripInlineHashComment(line))
}

func stripInlineHashComment(s string) string {
	before, _, _ := strings.Cut(s, "#")
	return strings.Trim(before, " \t")
}
