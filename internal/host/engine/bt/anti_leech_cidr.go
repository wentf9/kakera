package bt

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/ports"
)

type (
	u128           struct{ hi, lo uint64 }
	ipRange[T any] struct{ start, end T }
	ipv4Range      = ipRange[uint32]
	ipv6Range      = ipRange[u128]
	ipInterval     struct {
		isV6 bool
		v4   ipv4Range
		v6   ipv6Range
	}
)

func u128FromAddr(addr netip.Addr) u128 {
	b := addr.As16()
	return u128{hi: binary.BigEndian.Uint64(b[:8]), lo: binary.BigEndian.Uint64(b[8:])}
}

func (a u128) cmp(b u128) int {
	if c := cmp.Compare(a.hi, b.hi); c != 0 {
		return c
	}
	return cmp.Compare(a.lo, b.lo)
}

func (a u128) adjacentOrOverlap(next u128) bool {
	if next.cmp(a) <= 0 {
		return true
	}
	if a.lo < math.MaxUint64 {
		return next == u128{hi: a.hi, lo: a.lo + 1}
	}
	return a.hi < math.MaxUint64 && next == u128{hi: a.hi + 1, lo: 0}
}

func v4FromAddr(addr netip.Addr) uint32 {
	b := addr.As4()
	return binary.BigEndian.Uint32(b[:])
}

type compiledCIDRSet struct {
	v4       []ipv4Range
	v6       []ipv6Range
	rawCount int
}

func buildCompiledCIDRSet(intervals []ipInterval) *compiledCIDRSet {
	if len(intervals) == 0 {
		return &compiledCIDRSet{}
	}
	var v4 []ipv4Range
	var v6 []ipv6Range
	for _, iv := range intervals {
		if iv.isV6 {
			v6 = append(v6, iv.v6)
		} else {
			v4 = append(v4, iv.v4)
		}
	}
	return &compiledCIDRSet{
		v4: coalesceRanges(v4, cmp.Compare[uint32], func(a, b uint32) bool {
			return b <= a || (a < math.MaxUint32 && b == a+1)
		}),
		v6:       coalesceRanges(v6, u128.cmp, u128.adjacentOrOverlap),
		rawCount: len(intervals),
	}
}

func coalesceRanges[T any](ranges []ipRange[T], cmpT func(T, T) int, adj func(T, T) bool) []ipRange[T] {
	if len(ranges) <= 1 {
		return ranges
	}
	slices.SortFunc(ranges, func(a, b ipRange[T]) int {
		if c := cmpT(a.start, b.start); c != 0 {
			return c
		}
		return cmpT(a.end, b.end)
	})
	out := ranges[:1]
	for _, cur := range ranges[1:] {
		last := &out[len(out)-1]
		if adj(last.end, cur.start) {
			if cmpT(cur.end, last.end) > 0 {
				last.end = cur.end
			}
			continue
		}
		out = append(out, cur)
	}
	return out
}

func (s *compiledCIDRSet) count() int {
	if s == nil {
		return 0
	}
	return len(s.v4) + len(s.v6)
}

func (s *compiledCIDRSet) contains(addr netip.Addr) bool {
	if s == nil || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is4() {
		return containsRange(s.v4, v4FromAddr(addr), cmp.Compare[uint32])
	}
	return containsRange(s.v6, u128FromAddr(addr), u128.cmp)
}

func containsRange[T any](ranges []ipRange[T], target T, cmpT func(T, T) int) bool {
	lo, hi := 0, len(ranges)
	for lo < hi {
		if mid := lo + (hi-lo)/2; cmpT(ranges[mid].end, target) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < len(ranges) && cmpT(target, ranges[lo].start) >= 0
}

func errInvalidExternalRange(reason string) error {
	return fmt.Errorf("%w: %w: %s", ErrInvalidConfig, ports.ErrInvalidArgument, reason)
}

func parseCleanAddr(raw string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(strings.Trim(raw, " \t"))
	if err != nil || !addr.IsValid() || addr.Zone() != "" {
		return netip.Addr{}, errInvalidExternalRange("invalid external IP address")
	}
	return addr, nil
}

func makeV4Interval(s, e uint32) (ipInterval, error) {
	if s > e || (s == 0 && e == math.MaxUint32) {
		return ipInterval{}, errInvalidExternalRange("reversed or full-space external IPv4 range")
	}
	return ipInterval{v4: ipv4Range{start: s, end: e}}, nil
}

func makeV6Interval(s, e u128) (ipInterval, error) {
	if s.cmp(e) > 0 || (s == (u128{}) && e == (u128{math.MaxUint64, math.MaxUint64})) {
		return ipInterval{}, errInvalidExternalRange("reversed or full-space external IPv6 range")
	}
	return ipInterval{isV6: true, v6: ipv6Range{start: s, end: e}}, nil
}

func parseExternalIPRange(raw string) (ipInterval, error) {
	s := strings.Trim(raw, " \t")
	if s == "" || hasControlChars(s) || strings.ContainsRune(s, '%') {
		return ipInterval{}, errInvalidExternalRange("empty, control-char, or zoned external IP range")
	}
	if addr, err := parseCleanAddr(s); err == nil {
		if addr = addr.Unmap(); addr.Is4() {
			v := v4FromAddr(addr)
			return ipInterval{v4: ipv4Range{start: v, end: v}}, nil
		}
		v := u128FromAddr(addr)
		return ipInterval{isV6: true, v6: ipv6Range{start: v, end: v}}, nil
	}
	if dash := strings.LastIndexByte(s, '-'); dash > 0 && dash < len(s)-1 {
		return parseDashIPRange(s[:dash], s[dash+1:])
	}
	if strings.ContainsRune(s, '/') {
		p, err := netip.ParsePrefix(s)
		if err != nil || !p.IsValid() {
			return ipInterval{}, errInvalidExternalRange("invalid external CIDR")
		}
		return prefixToInterval(p)
	}
	return ipInterval{}, errInvalidExternalRange("invalid external IP or range")
}

func prefixToInterval(p netip.Prefix) (ipInterval, error) {
	p = unmapPrefix(p)
	if p.Bits() <= 0 {
		return ipInterval{}, errInvalidExternalRange("catch-all /0 prefix is not allowed")
	}
	if p.Addr().Is4() {
		start := v4FromAddr(p.Addr())
		return makeV4Interval(start, start|(^uint32(0)>>uint(p.Bits())))
	}
	start := u128FromAddr(p.Addr())
	switch {
	case p.Bits() >= 128:
		return makeV6Interval(start, start)
	case p.Bits() >= 64:
		return makeV6Interval(start, u128{hi: start.hi, lo: start.lo | (^uint64(0) >> uint(p.Bits()-64))})
	default:
		return makeV6Interval(start, u128{hi: start.hi | (^uint64(0) >> uint(p.Bits())), lo: math.MaxUint64})
	}
}

func parseDashIPRange(leftRaw, rightRaw string) (ipInterval, error) {
	endAddr, err := parseCleanAddr(rightRaw)
	if err != nil {
		return ipInterval{}, err
	}
	startAddr, err := parseRangeStartAddr(strings.Trim(leftRaw, " \t"))
	if err != nil {
		return ipInterval{}, err
	}
	if startAddr.Is4() != endAddr.Is4() || startAddr.Is4In6() != endAddr.Is4In6() {
		return ipInterval{}, errInvalidExternalRange("mixed IPv4/IPv6 external range")
	}
	startAddr, endAddr = startAddr.Unmap(), endAddr.Unmap()
	if startAddr.Is4() {
		return makeV4Interval(v4FromAddr(startAddr), v4FromAddr(endAddr))
	}
	return makeV6Interval(u128FromAddr(startAddr), u128FromAddr(endAddr))
}

func parseRangeStartAddr(left string) (netip.Addr, error) {
	if addr, err := parseCleanAddr(left); err == nil {
		return addr, nil
	}
	// Scan ':' left-to-right to strip PeerGuardian "Description:" without breaking embedded IPv6 colons.
	for i := range len(left) {
		if left[i] == ':' {
			if addr, err := parseCleanAddr(left[i+1:]); err == nil {
				return addr, nil
			}
		}
	}
	return netip.Addr{}, errInvalidExternalRange("invalid external IP range start")
}
