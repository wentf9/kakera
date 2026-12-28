package routeprefix

import (
	"errors"
	"fmt"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

// MaxPrefixBytes is the maximum allowed byte length of a compat route prefix.
const MaxPrefixBytes = 128

// Canonical native API namespaces and compat adapter intrinsic root routes.
const (
	NativeAPIRootPrefix = "/kakera"
	NativeAPIV1Prefix   = "/kakera/api/v1"

	Aria2IntrinsicRoute        = "/jsonrpc"
	QBittorrentIntrinsicRoute  = "/api/v2"
	TransmissionIntrinsicRoute = "/transmission/rpc"
)

// ErrInvalidPrefix is returned when a route prefix fails syntax or reserved-route validation.
var ErrInvalidPrefix = errors.New("routeprefix: invalid route prefix")

// ErrPrefixConflict is returned when two compat route prefixes overlap on a path segment boundary.
var ErrPrefixConflict = errors.New("routeprefix: route prefixes conflict")

// CompatRoute pairs an optional user-configured path_prefix ("" for unprefixed root mount)
// with the compatibility adapter's non-empty canonical intrinsic route prefix.
type CompatRoute struct {
	Prefix         string
	IntrinsicRoute string
}

// ReservedPrefixes returns a fresh copy of the system-reserved route prefixes.
func ReservedPrefixes() []string {
	return []string{NativeAPIRootPrefix, "/healthz", "/metrics", "/debug"}
}

// ValidateCompatPrefix validates an optional compat route prefix.
// Empty string "" is valid and mounts the adapter at its intrinsic protocol path.
func ValidateCompatPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	return ValidateNonEmptyCompatPrefix(prefix)
}

// ValidateNonEmptyCompatPrefix validates that prefix is a canonical, non-empty, non-reserved route prefix.
func ValidateNonEmptyCompatPrefix(prefix string) error {
	if prefix == "" {
		return fmt.Errorf("%w: must not be empty", ErrInvalidPrefix)
	}
	if len(prefix) > MaxPrefixBytes {
		return fmt.Errorf("%w: exceeds %d bytes", ErrInvalidPrefix, MaxPrefixBytes)
	}
	if hasControlBytes(prefix) {
		return fmt.Errorf("%w: must not contain control characters", ErrInvalidPrefix)
	}
	if !hasCanonicalSlashShape(prefix) {
		return fmt.Errorf("%w: %q must start with '/' and not end with '/'", ErrInvalidPrefix, redact.Text(prefix))
	}
	for seg := range strings.SplitSeq(prefix[1:], "/") {
		if !isValidSegment(seg) {
			return fmt.Errorf("%w: %q contains invalid path segment", ErrInvalidPrefix, redact.Text(prefix))
		}
	}
	for _, reserved := range ReservedPrefixes() {
		if PrefixesOverlap(prefix, reserved) {
			return fmt.Errorf("%w: %q conflicts with reserved route %q", ErrInvalidPrefix, redact.Text(prefix), reserved)
		}
	}
	return nil
}

// EffectivePrefix validates route and returns the effective gateway prefix it claims:
// route.Prefix when non-empty, or route.IntrinsicRoute when route.Prefix is empty.
func EffectivePrefix(route CompatRoute) (string, error) {
	if err := ValidateCompatPrefix(route.Prefix); err != nil {
		return "", err
	}
	if err := ValidateNonEmptyCompatPrefix(route.IntrinsicRoute); err != nil {
		return "", err
	}
	if route.Prefix != "" {
		return route.Prefix, nil
	}
	return route.IntrinsicRoute, nil
}

// PrefixesOverlap reports whether two route prefixes overlap on a case-insensitive path segment boundary.
// Empty or non-canonical prefixes fail closed by returning true.
func PrefixesOverlap(a, b string) bool {
	if !hasCanonicalSlashShape(a) || !hasCanonicalSlashShape(b) {
		return true
	}
	la := strings.ToLower(a)
	lb := strings.ToLower(b)
	return la == lb || strings.HasPrefix(la, lb+"/") || strings.HasPrefix(lb, la+"/")
}

// PrefixesDisjoint validates every non-empty prefix and verifies that no two prefixes overlap.
func PrefixesDisjoint(prefixes ...string) error {
	for _, prefix := range prefixes {
		if err := ValidateNonEmptyCompatPrefix(prefix); err != nil {
			return err
		}
	}
	for i := range len(prefixes) {
		for j := i + 1; j < len(prefixes); j++ {
			if PrefixesOverlap(prefixes[i], prefixes[j]) {
				return fmt.Errorf("%w: %q and %q overlap", ErrPrefixConflict, redact.Text(prefixes[i]), redact.Text(prefixes[j]))
			}
		}
	}
	return nil
}

// CompatRoutesDisjoint validates every compat route and verifies that no two effective prefixes overlap.
func CompatRoutesDisjoint(routes ...CompatRoute) error {
	if len(routes) == 0 {
		return nil
	}
	effective := make([]string, 0, len(routes))
	for _, route := range routes {
		eff, err := EffectivePrefix(route)
		if err != nil {
			return err
		}
		effective = append(effective, eff)
	}
	return PrefixesDisjoint(effective...)
}

// MatchSegmentPrefix strips a canonical case-sensitive segment prefix from reqPath.
func MatchSegmentPrefix(reqPath, prefix string) (rest string, ok bool) {
	if !hasCanonicalSlashShape(prefix) {
		return "", false
	}
	rest, ok = strings.CutPrefix(reqPath, prefix)
	if !ok {
		return "", false
	}
	if rest != "" && rest[0] != '/' {
		return "", false
	}
	return rest, true
}

// CookiePath validates a non-empty prefix and returns its canonical trailing-slash HTTP cookie path.
func CookiePath(prefix string) (string, error) {
	if err := ValidateNonEmptyCompatPrefix(prefix); err != nil {
		return "", err
	}
	return prefix + "/", nil
}

// CompatCookiePath resolves the effective route prefix for an optional compat prefix and intrinsic route,
// returning its canonical trailing-slash HTTP cookie path (e.g. "/api/v2/" when unprefixed or "/qb/" when prefixed).
func CompatCookiePath(prefix, intrinsic string) (string, error) {
	eff, err := EffectivePrefix(CompatRoute{Prefix: prefix, IntrinsicRoute: intrinsic})
	if err != nil {
		return "", err
	}
	return eff + "/", nil
}

func hasCanonicalSlashShape(p string) bool {
	return p != "" && p[0] == '/' && p[len(p)-1] != '/'
}

func hasControlBytes(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isValidSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	for i := range len(seg) {
		if !isUnreservedSegmentByte(seg[i]) {
			return false
		}
	}
	return true
}

func isUnreservedSegmentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '~' || b == '-'
}
