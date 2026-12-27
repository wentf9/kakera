package bt

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/ports"
)

func TestCompiledCIDRParseAndBounds(t *testing.T) {
	defer verifyNoLeaks(t)

	validRanges := []struct {
		raw      string
		inAddrs  []string
		outAddrs []string
	}{
		{
			raw:      "203.0.113.5",
			inAddrs:  []string{"203.0.113.5", "::ffff:203.0.113.5"},
			outAddrs: []string{"203.0.113.4", "203.0.113.6"},
		},
		{
			raw:      "::ffff:203.0.113.9",
			inAddrs:  []string{"203.0.113.9"},
			outAddrs: []string{"203.0.113.8"},
		},
		{
			raw:      "198.51.100.0/24",
			inAddrs:  []string{"198.51.100.0", "198.51.100.42", "198.51.100.255"},
			outAddrs: []string{"198.51.99.255", "198.51.101.0"},
		},
		{
			raw:      "::ffff:198.51.100.0/120",
			inAddrs:  []string{"198.51.100.1", "198.51.100.254"},
			outAddrs: []string{"198.51.101.0"},
		},
		{
			raw:      "2001:db8:bad::/48",
			inAddrs:  []string{"2001:db8:bad::", "2001:db8:bad:ffff:ffff:ffff:ffff:ffff"},
			outAddrs: []string{"2001:db8:bac:ffff:ffff:ffff:ffff:ffff", "2001:db8:bae::"},
		},
		{
			raw:      "2001:db8::/64",
			inAddrs:  []string{"2001:db8::", "2001:db8::ffff:ffff:ffff:ffff"},
			outAddrs: []string{"2001:db8:0:1::"},
		},
		{
			raw:      "2001:db8::/65",
			inAddrs:  []string{"2001:db8::", "2001:db8::7fff:ffff:ffff:ffff"},
			outAddrs: []string{"2001:db8::8000:0:0:0"},
		},
		{
			raw:      "192.0.2.1-192.0.2.254",
			inAddrs:  []string{"192.0.2.1", "192.0.2.100", "192.0.2.254"},
			outAddrs: []string{"192.0.2.0", "192.0.2.255"},
		},
		{
			raw:      "Taipei-Torrent:192.0.2.10-192.0.2.20",
			inAddrs:  []string{"192.0.2.10", "192.0.2.20"},
			outAddrs: []string{"192.0.2.9", "192.0.2.21"},
		},
		{
			raw:      "ISP/Corp:192.0.2.30-192.0.2.40",
			inAddrs:  []string{"192.0.2.30", "192.0.2.40"},
			outAddrs: []string{"192.0.2.29", "192.0.2.41"},
		},
		{
			raw:      "Evil:Client:2001:db8:1::1-2001:db8:1::ff",
			inAddrs:  []string{"2001:db8:1::1", "2001:db8:1::80", "2001:db8:1::ff"},
			outAddrs: []string{"2001:db8:1::", "2001:db8:1::100"},
		},
		{
			raw:      "2001:db8:2::1-2001:db8:2::10",
			inAddrs:  []string{"2001:db8:2::1", "2001:db8:2::10"},
			outAddrs: []string{"2001:db8:2::11"},
		},
		{
			raw:      "::ffff:203.0.113.1-::ffff:203.0.113.5",
			inAddrs:  []string{"203.0.113.1", "203.0.113.5"},
			outAddrs: []string{"203.0.113.6"},
		},
	}

	for _, tc := range validRanges {
		iv, err := parseExternalIPRange(tc.raw)
		if err != nil {
			t.Fatalf("parseExternalIPRange(%q) failed: %v", tc.raw, err)
		}
		set := buildCompiledCIDRSet([]ipInterval{iv})
		for _, in := range tc.inAddrs {
			if !set.contains(netip.MustParseAddr(in)) {
				t.Fatalf("range %q must contain %s", tc.raw, in)
			}
		}
		for _, out := range tc.outAddrs {
			if set.contains(netip.MustParseAddr(out)) {
				t.Fatalf("range %q must not contain %s", tc.raw, out)
			}
		}
	}

	invalidRanges := []string{
		"",
		"   ",
		"203.0.113.1\x00",
		"203.0.113.1\n",
		"fe80::1%eth0",
		"fe80::1%eth0-fe80::2%eth0",
		"0.0.0.0/0",
		"::/0",
		"::ffff:0:0/96",
		"0.0.0.0-255.255.255.255",
		"Evil:0.0.0.0-255.255.255.255",
		"::-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"Evil:::-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"203.0.113.10-203.0.113.5",
		"2001:db8::10-2001:db8::5",
		"203.0.113.1-2001:db8::1",
		"203.0.113.1-::ffff:203.0.113.2",
		"not-an-ip",
		"203.0.113.1/33",
		"foo:203.0.113.1",
		"badstart-203.0.113.5",
	}
	for _, bad := range invalidRanges {
		if _, err := parseExternalIPRange(bad); err == nil {
			t.Fatalf("expected parseExternalIPRange(%q) to fail closed", bad)
		} else if !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("parseExternalIPRange(%q) err = %v, want ErrInvalidConfig+ErrInvalidArgument", bad, err)
		}
	}
}

func TestCompiledCIDRCoalesceAndMaxOverflowBounds(t *testing.T) {
	defer verifyNoLeaks(t)

	var nilSet *compiledCIDRSet
	if nilSet.count() != 0 || nilSet.contains(netip.MustParseAddr("203.0.113.1")) {
		t.Fatalf("nil compiledCIDRSet must fail closed")
	}
	emptySet := buildCompiledCIDRSet(nil)
	if emptySet.count() != 0 || emptySet.contains(netip.Addr{}) {
		t.Fatalf("empty compiledCIDRSet must fail closed")
	}

	rawList := []string{
		"203.0.113.0/25",
		"203.0.113.128/25",
		"203.0.113.50-203.0.113.60",
		"255.255.255.254",
		"255.255.255.255",
		"255.255.255.255",
		"0.0.0.0",
		"0.0.0.1",
		"2001:db8::ffff:ffff:ffff:fffe",
		"2001:db8::ffff:ffff:ffff:ffff",
		"2001:db8:0:1::0",
		"ffff:ffff:ffff:ffff:ffff:ffff:ffff:fffe",
		"ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
	}
	intervals := make([]ipInterval, 0, len(rawList))
	for _, r := range rawList {
		iv, err := parseExternalIPRange(r)
		if err != nil {
			t.Fatalf("parseExternalIPRange(%q): %v", r, err)
		}
		intervals = append(intervals, iv)
	}
	set := buildCompiledCIDRSet(intervals)
	if len(set.v4) != 3 || len(set.v6) != 2 || set.count() != 5 {
		t.Fatalf("unexpected coalesced counts: v4=%d v6=%d total=%d", len(set.v4), len(set.v6), set.count())
	}

	for _, addr := range []string{
		"0.0.0.0", "0.0.0.1", "203.0.113.0", "203.0.113.128", "203.0.113.255",
		"255.255.255.254", "255.255.255.255",
		"2001:db8::ffff:ffff:ffff:ffff", "2001:db8:0:1::0",
		"ffff:ffff:ffff:ffff:ffff:ffff:ffff:fffe", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"2001:db8:0:1::0%eth0",
	} {
		if !set.contains(netip.MustParseAddr(addr)) {
			t.Fatalf("expected coalesced set to contain %s", addr)
		}
	}
	for _, addr := range []string{
		"0.0.0.2", "203.0.112.255", "203.0.114.0", "255.255.255.253",
		"2001:db8::ffff:ffff:ffff:fffd", "2001:db8:0:1::1",
		"ffff:ffff:ffff:ffff:ffff:ffff:ffff:fffd",
	} {
		if set.contains(netip.MustParseAddr(addr)) {
			t.Fatalf("expected coalesced set NOT to contain %s", addr)
		}
	}

	v4Addr := netip.MustParseAddr("203.0.113.128")
	v4MappedAddr := netip.MustParseAddr("::ffff:203.0.113.128")
	v6Addr := netip.MustParseAddr("2001:db8:0:1::0")
	if allocs := testing.AllocsPerRun(100, func() {
		_ = set.contains(v4Addr)
		_ = set.contains(v4MappedAddr)
		_ = set.contains(v6Addr)
	}); allocs != 0 {
		t.Fatalf("compiledCIDRSet.contains allocated %v times per run, want 0", allocs)
	}
}

func TestExternalAntiLeechJSONRulesetParsing(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := "\xEF\xBB\xBF" + `{
		"version": 1,
		"name": "community-blocklist",
		"updated_at": "2026-12-22T00:00:00Z",
		"allowed_cidrs": ["203.0.113.5/32"],
		"allowed_peer_ids": ["-XL"],
		"blocked_cidrs": ["203.0.113.5", "0.0.0.0/0", "Evil:198.51.100.1-198.51.100.5", "not-a-cidr"],
		"blocked_peer_ids": ["-XL00", "re:^BAD[0-9]+", "re:[unclosed", ""],
		"blocked_client_names": ["FakeClient", "bad\nctrl", "re:(?i)^leech/"]
	}`
	parsed, err := parseExternalAntiLeechRuleset(strings.NewReader(payload))
	if err != nil {
		t.Fatalf("parseExternalAntiLeechRuleset(valid JSON): %v", err)
	}
	if len(parsed.intervals) != 2 || len(parsed.peerIDs) != 2 || len(parsed.clientNames) != 2 || parsed.skipped != 5 {
		t.Fatalf("unexpected parsed JSON counts: iv=%d pid=%d cn=%d skipped=%d",
			len(parsed.intervals), len(parsed.peerIDs), len(parsed.clientNames), parsed.skipped)
	}

	compiled := compileSubscribedRulesets([]parsedExternalRuleset{parsed})
	if !compiled.matchesBlockedAddr(netip.MustParseAddr("203.0.113.5")) || !compiled.matchesBlockedAddr(netip.MustParseAddr("198.51.100.3")) {
		t.Fatalf("expected JSON CIDRs/ranges matched (and allowed_cidrs ignored)")
	}
	if ok, rule := compiled.matchPeerID(makePeerID("-XL0099")); !ok || rule != "sub:-XL00" {
		t.Fatalf("matchPeerID literal = (%v, %q), want (true, sub:-XL00)", ok, rule)
	}
	if ok, rule := compiled.matchPeerID(makePeerID("BAD42")); !ok || rule != "sub:re:^BAD[0-9]+" {
		t.Fatalf("matchPeerID regex = (%v, %q)", ok, rule)
	}
	if ok, _ := compiled.matchPeerID([20]byte{}); ok {
		t.Fatalf("zero peerID must not match subscribed rules")
	}
	if ok, rule := compiled.matchClientName("My FakeClient/1.0"); !ok || rule != "sub:FakeClient" {
		t.Fatalf("matchClientName literal = (%v, %q)", ok, rule)
	}
	if ok, rule := compiled.matchClientName("LEECH/2.0"); !ok || rule != "sub:re:(?i)^leech/" {
		t.Fatalf("matchClientName regex = (%v, %q)", ok, rule)
	}

	for _, validEmpty := range []string{
		`{"version":1,"blocked_cidrs":[]}`,
		`{"version":0,"blocked_peer_ids":[],"blocked_client_names":[]}`,
		`{"blocked_cidrs":[]}`,
	} {
		got, err := parseExternalAntiLeechRuleset(strings.NewReader(validEmpty))
		if err != nil || len(got.intervals) != 0 || len(got.peerIDs) != 0 || len(got.clientNames) != 0 {
			t.Fatalf("valid empty JSON %q = (%+v, %v)", validEmpty, got, err)
		}
	}

	for _, bad := range []string{
		`{"error":"rate limited"}`,
		`{}`,
		`{"version":2,"blocked_cidrs":["203.0.113.1"]}`,
		`{"version":"1","blocked_cidrs":["203.0.113.1"]}`,
		`{"version":null,"blocked_cidrs":["203.0.113.1"]}`,
		`{"blocked_cidrs":null}`,
		`{"blocked_cidrs":"203.0.113.1"}`,
		`{"blocked_cidrs":[123]}`,
		`{"blocked_cidrs":["0.0.0.0/0","garbage"]}`,
		`{"blocked_peer_ids":["re:[bad"]}`,
		`{"blocked_cidrs":["203.0.113.1"]} trailing`,
		`{"allowed_cidrs":["203.0.113.1"]}`,
		`{"blocked_cidrs":["203.0.113.1"],"blocked_cidrs":[]}`,
		`["203.0.113.1"]`,
	} {
		if _, err := parseExternalAntiLeechRuleset(strings.NewReader(bad)); err == nil {
			t.Fatalf("expected invalid JSON %q to fail closed", bad)
		}
	}
}

func TestExternalAntiLeechTextRulesetParsing(t *testing.T) {
	defer verifyNoLeaks(t)

	for _, empty := range []string{
		"",
		"\xEF\xBB\xBF   \r\n\t\n",
		"# comment\n; semicolon comment\r\n// slash comment\n",
	} {
		got, err := parseExternalAntiLeechRuleset(strings.NewReader(empty))
		if err != nil || len(got.intervals) != 0 || len(got.peerIDs) != 0 || len(got.clientNames) != 0 {
			t.Fatalf("empty/comment text %q = (%+v, %v)", empty, got, err)
		}
	}

	text := "\xEF\xBB\xBF" + strings.Join([]string{
		"# Header comment",
		"; Another comment",
		"// C-style comment",
		"203.0.113.10 # inline comment",
		"198.51.100.0/24   # cidr inline comment",
		"CIDR: 2001:db8:bad::/48 # v6 cidr",
		"IP: 203.0.113.20 # single ip directive",
		"Evil-Peer:192.0.2.1-192.0.2.10 # p2p range",
		"2001:db8:2::1-2001:db8:2::5",
		"PEER_ID: -XL00",
		"peer_id:re:^EVIL\\d+",
		"Client_Name: Ghost Leech #1",
		"client: re:(?i)^badclient/",
		"0.0.0.0/0",
	}, "\r\n")

	parsed, err := parseExternalAntiLeechRuleset(strings.NewReader(text))
	if err != nil {
		t.Fatalf("parseExternalAntiLeechRuleset(text): %v", err)
	}
	if len(parsed.intervals) != 6 || len(parsed.peerIDs) != 2 || len(parsed.clientNames) != 2 || parsed.skipped != 1 {
		t.Fatalf("unexpected text parse counts: iv=%d pid=%d cn=%d skipped=%d",
			len(parsed.intervals), len(parsed.peerIDs), len(parsed.clientNames), parsed.skipped)
	}
	compiled := compileSubscribedRulesets([]parsedExternalRuleset{parsed})
	for _, ip := range []string{"203.0.113.10", "198.51.100.99", "2001:db8:bad::1", "203.0.113.20", "192.0.2.5", "2001:db8:2::3"} {
		if !compiled.matchesBlockedAddr(netip.MustParseAddr(ip)) {
			t.Fatalf("expected %s blocked by compiled text rules", ip)
		}
	}
	if ok, rule := compiled.matchClientName("Ghost Leech #1 v2"); !ok || rule != "sub:Ghost Leech #1" {
		t.Fatalf("client_name with '#' = (%v, %q)", ok, rule)
	}
	if ok, rule := compiled.matchPeerID(makePeerID("-XL0012")); !ok || rule != "sub:-XL00" {
		t.Fatalf("peer_id directive = (%v, %q)", ok, rule)
	}

	if _, err := parseExternalAntiLeechRuleset(nil); err == nil {
		t.Fatalf("expected nil reader error")
	}
	for _, bad := range []string{
		"<!DOCTYPE html><html><body>404</body></html>",
		"  <html><head><title>Blocked</title></head></html>",
		"<head><title>err</title></head>",
		"<body>rate limited</body>",
		"203.0.113.1\x00\n",
		"Service Unavailable\nPlease try again later\n",
		"0.0.0.0/0\n::/0\n",
		"peer_id: -XL\x0b\n",
	} {
		if _, err := parseExternalAntiLeechRuleset(strings.NewReader(bad)); err == nil {
			t.Fatalf("expected bad payload %q to fail closed", bad)
		}
	}
	oversized := bytes.Repeat([]byte("203.0.113.1\n"), (maxAntiLeechRuleBodyBytes/12)+2)
	if _, err := parseExternalAntiLeechRuleset(bytes.NewReader(oversized)); err == nil {
		t.Fatalf("expected >4 MiB payload to fail closed")
	}
}

func TestExternalAntiLeechCompileDedupAndGlobalCaps(t *testing.T) {
	defer verifyNoLeaks(t)

	var set1, set2 parsedExternalRuleset
	halfPat := maxSubscribedPeerIDPatterns/2 + 100
	for i := range halfPat {
		p1 := fmt.Sprintf("-A%05d", i)
		c1 := fmt.Sprintf("ClientA-%05d", i)
		cp1, _ := compileSinglePattern(p1, false)
		cc1, _ := compileSinglePattern(c1, true)
		set1.peerIDs = append(set1.peerIDs, p1)
		set1.compiledPeerIDs = append(set1.compiledPeerIDs, cp1)
		set1.clientNames = append(set1.clientNames, c1)
		set1.compiledClientNames = append(set1.compiledClientNames, cc1)

		p2 := fmt.Sprintf("-B%05d", i)
		c2 := fmt.Sprintf("ClientB-%05d", i)
		if i < 50 {
			p2 = p1
			c2 = c1
		}
		cp2, _ := compileSinglePattern(p2, false)
		cc2, _ := compileSinglePattern(c2, true)
		set2.peerIDs = append(set2.peerIDs, p2)
		set2.compiledPeerIDs = append(set2.compiledPeerIDs, cp2)
		set2.clientNames = append(set2.clientNames, c2)
		set2.compiledClientNames = append(set2.compiledClientNames, cc2)
	}

	halfCIDR := maxSubscribedCIDRs/2 + 100
	for i := range halfCIDR {
		v1 := uint32(10<<24) + uint32(i*2)
		set1.intervals = append(set1.intervals, ipInterval{v4: ipv4Range{start: v1, end: v1}})
		v2 := uint32(11<<24) + uint32(i*2)
		if i < 20 {
			v2 = v1
		}
		set2.intervals = append(set2.intervals, ipInterval{v4: ipv4Range{start: v2, end: v2}})
	}

	compiled := compileSubscribedRulesets([]parsedExternalRuleset{set1, set2})
	if compiled.cidrCount != maxSubscribedCIDRs || compiled.cidrs.rawCount != maxSubscribedCIDRs {
		t.Fatalf("cidr cap = (%d, raw=%d), want %d", compiled.cidrCount, compiled.cidrs.rawCount, maxSubscribedCIDRs)
	}
	if len(compiled.blockedPeerIDs) != maxSubscribedPeerIDPatterns {
		t.Fatalf("peerID cap = %d, want %d", len(compiled.blockedPeerIDs), maxSubscribedPeerIDPatterns)
	}
	if len(compiled.blockedClientNames) != maxSubscribedClientNamePatterns {
		t.Fatalf("clientName cap = %d, want %d", len(compiled.blockedClientNames), maxSubscribedClientNamePatterns)
	}
}
