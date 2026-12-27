package extproto

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const (
	maxKnownHostsBytes = 16 * miB
	defaultSSHPort     = "22"
)

type knownHostPattern struct {
	hashed   bool
	wildcard bool
	literal  string
	salt     []byte
	digest   []byte
}

func (p knownHostPattern) matchesAny(candidates []string) bool {
	if p.wildcard {
		return true
	}
	for _, c := range candidates {
		if p.hashed {
			if hmac.Equal(hmacSHA1Bytes(p.salt, []byte(c)), p.digest) {
				return true
			}
			continue
		}
		if p.literal == c {
			return true
		}
	}
	return false
}

func hmacSHA1Bytes(key, msg []byte) []byte {
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil)
}

type knownHostEntry struct {
	revoked       bool
	certAuthority bool
	patterns      []knownHostPattern
	key           ssh.PublicKey
	authKey       []byte
}

func FailClosedHostKeyCallback() ssh.HostKeyCallback {
	return func(hostname string, _ net.Addr, _ ssh.PublicKey) error {
		return wrapRedactedErr(ErrHostKeyRejected, "no SFTP known_hosts configured for "+redact.Text(hostname), nil)
	}
}

// ParseKnownHostsCallback validates @cert-authority lines for OpenSSH file compatibility without trusting them, and lets @revoked override matches.
func ParseKnownHostsCallback(data []byte) (ssh.HostKeyCallback, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: %w: known_hosts data is empty", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if len(data) > maxKnownHostsBytes {
		return nil, fmt.Errorf("%w: %w: known_hosts exceeds %d byte cap", ErrInvalidConfig, ports.ErrInvalidArgument, maxKnownHostsBytes)
	}

	var entries []knownHostEntry
	for idx, rawLine := range bytes.Split(data, []byte{'\n'}) {
		line := bytes.TrimSpace(bytes.TrimSuffix(rawLine, []byte{'\r'}))
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		entry, err := parseKnownHostsLine(idx+1, line)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("%w: %w: known_hosts contains no host key entries", ErrInvalidConfig, ports.ErrInvalidArgument)
	}

	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		return verifyKnownHost(entries, hostname, remote, key)
	}, nil
}

func parseKnownHostsLine(lineNum int, line []byte) (knownHostEntry, error) {
	var entry knownHostEntry
	rest := line

	if rest[0] == '@' {
		marker, afterMarker, ok := cutWhitespaceField(rest)
		if !ok {
			return knownHostEntry{}, fmt.Errorf("%w: %w: known_hosts line %d: malformed marker", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
		}
		switch string(marker) {
		case "@revoked":
			entry.revoked = true
		case "@cert-authority":
			entry.certAuthority = true
		default:
			return knownHostEntry{}, fmt.Errorf("%w: %w: known_hosts line %d: unsupported marker %q", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum, redact.Text(string(marker)))
		}
		rest = afterMarker
	}

	hostField, keyField, ok := cutWhitespaceField(rest)
	if !ok || len(hostField) == 0 || len(keyField) == 0 {
		return knownHostEntry{}, fmt.Errorf("%w: %w: known_hosts line %d: missing host or key field", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
	}
	patterns, err := parseKnownHostPatterns(lineNum, string(hostField), entry.revoked)
	if err != nil {
		return knownHostEntry{}, err
	}

	pubKey, _, opts, _, err := ssh.ParseAuthorizedKey(keyField)
	if err != nil || pubKey == nil || len(opts) > 0 {
		return knownHostEntry{}, fmt.Errorf("%w: %w: known_hosts line %d: invalid SSH public key", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
	}

	entry.patterns = patterns
	entry.key = pubKey
	entry.authKey = ssh.MarshalAuthorizedKey(pubKey)
	return entry, nil
}

func parseKnownHostPatterns(lineNum int, raw string, allowWildcard bool) ([]knownHostPattern, error) {
	if hasControlChars(raw) {
		return nil, fmt.Errorf("%w: %w: known_hosts line %d: host pattern contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
	}
	parts := strings.Split(raw, ",")
	patterns := make([]knownHostPattern, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			return nil, fmt.Errorf("%w: %w: known_hosts line %d: empty host pattern", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
		}
		pat, err := parseSingleKnownHostPattern(lineNum, part, allowWildcard)
		if err != nil {
			return nil, err
		}
		patterns = append(patterns, pat)
	}
	return patterns, nil
}

func parseSingleKnownHostPattern(lineNum int, pat string, allowWildcard bool) (knownHostPattern, error) {
	if strings.HasPrefix(pat, "|") {
		return parseHashedKnownHostPattern(lineNum, pat)
	}
	if pat == "*" {
		if !allowWildcard {
			return knownHostPattern{}, fmt.Errorf("%w: %w: known_hosts line %d: wildcard host pattern is forbidden for trusted entries", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
		}
		return knownHostPattern{wildcard: true}, nil
	}
	if strings.ContainsAny(pat, "*?!") {
		return knownHostPattern{}, fmt.Errorf("%w: %w: known_hosts line %d: unsupported wildcard/negated host pattern", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
	}
	return knownHostPattern{literal: normalizePatternLiteral(pat)}, nil
}

func parseHashedKnownHostPattern(lineNum int, pat string) (knownHostPattern, error) {
	parts := strings.Split(pat, "|")
	if len(parts) != 4 || parts[0] != "" || parts[1] != "1" || parts[2] == "" || parts[3] == "" {
		return knownHostPattern{}, fmt.Errorf("%w: %w: known_hosts line %d: invalid hashed host entry", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return knownHostPattern{}, fmt.Errorf("%w: %w: known_hosts line %d: invalid hashed host salt", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
	}
	digest, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil || len(digest) != sha1.Size {
		return knownHostPattern{}, fmt.Errorf("%w: %w: known_hosts line %d: invalid hashed host digest", ErrInvalidConfig, ports.ErrInvalidArgument, lineNum)
	}
	return knownHostPattern{
		hashed: true,
		salt:   salt,
		digest: digest,
	}, nil
}

func normalizePatternLiteral(pat string) string {
	lower := strings.ToLower(strings.TrimSpace(pat))
	if strings.HasPrefix(lower, "[") {
		if closeIdx := strings.LastIndex(lower, "]:"); closeIdx > 1 {
			host := strings.Trim(lower[1:closeIdx], "[]")
			port := lower[closeIdx+2:]
			if port == defaultSSHPort {
				return host
			}
			return "[" + host + "]:" + port
		}
	}
	return strings.Trim(lower, "[]")
}

func hostMatchCandidates(hostname string, remote net.Addr) []string {
	target := strings.TrimSpace(hostname)
	if target == "" && remote != nil {
		target = strings.TrimSpace(remote.String())
	}
	if target == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		clean := strings.ToLower(strings.Trim(target, "[]"))
		return []string{clean, "[" + clean + "]:" + defaultSSHPort}
	}
	cleanHost := strings.ToLower(strings.Trim(host, "[]"))
	if port == "" || port == defaultSSHPort {
		return []string{cleanHost, "[" + cleanHost + "]:" + defaultSSHPort}
	}
	return []string{"[" + cleanHost + "]:" + port}
}

func verifyKnownHost(entries []knownHostEntry, hostname string, remote net.Addr, key ssh.PublicKey) error {
	if key == nil {
		return wrapRedactedErr(ErrHostKeyRejected, "SSH server presented nil host key", nil)
	}
	candidates := hostMatchCandidates(hostname, remote)
	if len(candidates) == 0 {
		return wrapRedactedErr(ErrHostKeyRejected, "SSH target hostname is empty", nil)
	}
	presentedAuth := ssh.MarshalAuthorizedKey(key)

	hostMatched := false
	keyMatched := false
	for _, entry := range entries {
		if entry.certAuthority {
			continue
		}
		if !entryMatchesHost(entry.patterns, candidates) {
			continue
		}
		match := sshPublicKeysEqual(key, entry.key, presentedAuth, entry.authKey)
		if entry.revoked {
			if match {
				return wrapRedactedErr(ErrHostKeyRejected, "SSH host key is revoked for "+redact.Text(hostname), nil)
			}
			continue
		}
		hostMatched = true
		if match {
			keyMatched = true
		}
	}

	if keyMatched {
		return nil
	}
	if hostMatched {
		return wrapRedactedErr(ErrHostKeyRejected, "SSH host key mismatch for "+redact.Text(hostname), nil)
	}
	return wrapRedactedErr(ErrHostKeyRejected, "unknown SSH host "+redact.Text(hostname), nil)
}

func entryMatchesHost(patterns []knownHostPattern, candidates []string) bool {
	for _, pat := range patterns {
		if pat.matchesAny(candidates) {
			return true
		}
	}
	return false
}

func sshPublicKeysEqual(a, b ssh.PublicKey, aAuth, bAuth []byte) bool {
	if a == nil || b == nil {
		return false
	}
	typeOK := subtle.ConstantTimeCompare([]byte(a.Type()), []byte(b.Type())) == 1
	rawOK := subtle.ConstantTimeCompare(a.Marshal(), b.Marshal()) == 1
	authOK := subtle.ConstantTimeCompare(aAuth, bAuth) == 1
	return typeOK && rawOK && authOK
}

func cutWhitespaceField(b []byte) (field, rest []byte, ok bool) {
	b = bytes.TrimLeft(b, " \t")
	if len(b) == 0 {
		return nil, nil, false
	}
	i := bytes.IndexAny(b, " \t")
	if i < 0 {
		return b, nil, false
	}
	return b[:i], bytes.TrimLeft(b[i:], " \t"), true
}
