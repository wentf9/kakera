package config

import (
	"encoding/json/jsontext"
	"fmt"
	"net/netip"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/internal/routeprefix"
)

const (
	maxCompatUsernameBytes = 128
)

type CompatConfig struct {
	Aria2        CompatAria2Config
	QBittorrent  CompatProtocolConfig
	Transmission CompatProtocolConfig
}

type CompatAria2Config struct {
	Enabled       bool
	PathPrefix    string
	Secret        secret.Box
	AllowShutdown bool
}

type CompatProtocolConfig struct {
	Enabled    bool
	PathPrefix string
	Username   string
	Password   secret.Box
}

func ValidateCompatPathPrefix(prefix string) error {
	if err := routeprefix.ValidateCompatPrefix(prefix); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return nil
}

// IsLoopbackListenAddr reports whether listenAddr is a canonical loopback host
// (case-insensitive "localhost" or loopback IPv4/IPv6/IPv4-mapped IPv6 literal,
// optionally bracketed for IPv6). Valid non-loopback IP literals return
// (false, nil); empty, bracketed-IPv4, port-suffixed, non-localhost hostnames,
// or unparseable values return (false, error) wrapping ErrInvalidConfig.
func IsLoopbackListenAddr(listenAddr string) (bool, error) {
	host := strings.TrimSpace(listenAddr)
	if host == "" {
		return false, fmt.Errorf("%w: empty listen address", ErrInvalidConfig)
	}
	if strings.EqualFold(host, "localhost") {
		return true, nil
	}
	bracketed := false
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
		bracketed = true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false, fmt.Errorf("%w: parse listen address %q: %w", ErrInvalidConfig, redact.Text(listenAddr), err)
	}
	if bracketed && !addr.Is6() {
		return false, fmt.Errorf("%w: bracketed non-IPv6 listen address %q", ErrInvalidConfig, redact.Text(listenAddr))
	}
	return addr.WithZone("").Unmap().IsLoopback(), nil
}

func normalizeCompatUsername(field, raw string) (string, error) {
	if hasControlChars(raw) {
		return "", fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, field)
	}
	if strings.ContainsRune(raw, ':') {
		return "", fmt.Errorf("%w: %s must not contain ':'", ErrInvalidConfig, field)
	}
	trimmed := strings.TrimSpace(raw)
	if raw != "" && trimmed == "" {
		return "", fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, field)
	}
	return trimmed, nil
}

func validateCompatConfig(c *CompatConfig) error {
	if err := validateCompatAria2Config(&c.Aria2); err != nil {
		return err
	}
	if err := validateCompatProtocolConfig("compat.qbittorrent", &c.QBittorrent); err != nil {
		return err
	}
	if err := validateCompatProtocolConfig("compat.transmission", &c.Transmission); err != nil {
		return err
	}
	if err := routeprefix.CompatRoutesDisjoint(
		routeprefix.CompatRoute{Prefix: c.Aria2.PathPrefix, IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
		routeprefix.CompatRoute{Prefix: c.QBittorrent.PathPrefix, IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute},
		routeprefix.CompatRoute{Prefix: c.Transmission.PathPrefix, IntrinsicRoute: routeprefix.TransmissionIntrinsicRoute},
	); err != nil {
		return fmt.Errorf("%w: compat: %w", ErrInvalidConfig, err)
	}
	return nil
}

func validateCompatAria2Config(a *CompatAria2Config) error {
	if err := ValidateCompatPathPrefix(a.PathPrefix); err != nil {
		return fmt.Errorf("compat.aria2: %w", err)
	}
	if plain, ok := a.Secret.Reveal(); ok && hasControlChars(plain) {
		return fmt.Errorf("%w: compat.aria2.secret must not contain control characters", ErrInvalidConfig)
	}
	return nil
}

func validateCompatProtocolConfig(prefix string, p *CompatProtocolConfig) error {
	if err := ValidateCompatPathPrefix(p.PathPrefix); err != nil {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	trimmedUser, err := normalizeCompatUsername(prefix+".username", p.Username)
	if err != nil {
		return err
	}
	if len(trimmedUser) > maxCompatUsernameBytes {
		return fmt.Errorf("%w: %s.username exceeds %d bytes", ErrInvalidConfig, prefix, maxCompatUsernameBytes)
	}
	if p.Enabled && trimmedUser == "" {
		return fmt.Errorf("%w: %s.username must not be empty when enabled", ErrInvalidConfig, prefix)
	}
	if plain, ok := p.Password.Reveal(); ok && hasControlChars(plain) {
		return fmt.Errorf("%w: %s.password must not contain control characters", ErrInvalidConfig, prefix)
	}
	return nil
}

func validateCompatNonLoopbackAuth(srv *ServerConfig, c *CompatConfig) error {
	if ok, err := IsLoopbackListenAddr(srv.ListenAddr); err == nil && ok {
		return nil
	}
	if c.Aria2.Enabled && !hasNonEmptySecret(c.Aria2.Secret) {
		return fmt.Errorf("%w: compat.aria2.secret must be non-empty when listening on non-loopback address %q", ErrInvalidConfig, redact.Text(srv.ListenAddr))
	}
	if c.QBittorrent.Enabled && !hasNonEmptySecret(c.QBittorrent.Password) {
		return fmt.Errorf("%w: compat.qbittorrent.password must be non-empty when listening on non-loopback address %q", ErrInvalidConfig, redact.Text(srv.ListenAddr))
	}
	if c.Transmission.Enabled && !hasNonEmptySecret(c.Transmission.Password) {
		return fmt.Errorf("%w: compat.transmission.password must be non-empty when listening on non-loopback address %q", ErrInvalidConfig, redact.Text(srv.ListenAddr))
	}
	return nil
}

func hasNonEmptySecret(b secret.Box) bool {
	plain, ok := b.Reveal()
	return ok && strings.TrimSpace(plain) != ""
}

func applyCompatKey(dst *CompatConfig, spec FieldSpec, raw jsontext.Value) error {
	proto, field, ok := strings.Cut(strings.TrimPrefix(spec.Key, "compat."), ".")
	if !ok {
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
	switch proto {
	case "aria2":
		return applyCompatAria2Key(&dst.Aria2, field, spec.Key, raw)
	case "qbittorrent":
		return applyCompatProtocolKey(&dst.QBittorrent, field, spec.Key, raw)
	case "transmission":
		return applyCompatProtocolKey(&dst.Transmission, field, spec.Key, raw)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyCompatAria2Key(dst *CompatAria2Config, field, fullKey string, raw jsontext.Value) error {
	switch field {
	case "enabled":
		return decodeSparseJSON(raw, fullKey, false, &dst.Enabled)
	case "allow_shutdown":
		return decodeSparseJSON(raw, fullKey, false, &dst.AllowShutdown)
	case "path_prefix":
		var s string
		if err := decodeSparseJSON(raw, fullKey, false, &s); err != nil {
			return err
		}
		if hasControlChars(s) {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, fullKey)
		}
		dst.PathPrefix = s
		return nil
	case "secret":
		var s string
		if err := decodeSparseJSON(raw, fullKey, true, &s); err != nil {
			return err
		}
		if hasControlChars(s) {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, fullKey)
		}
		if s == "" {
			dst.Secret = secret.None()
		} else {
			dst.Secret = secret.New(s)
		}
		return nil
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, fullKey)
	}
}

func applyCompatProtocolKey(dst *CompatProtocolConfig, field, fullKey string, raw jsontext.Value) error {
	if field == "enabled" {
		return decodeSparseJSON(raw, fullKey, false, &dst.Enabled)
	}
	var s string
	if err := decodeSparseJSON(raw, fullKey, field == "password", &s); err != nil {
		return err
	}
	if hasControlChars(s) {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, fullKey)
	}
	switch field {
	case "path_prefix":
		dst.PathPrefix = s
	case "username":
		trimmed, err := normalizeCompatUsername(fullKey, s)
		if err != nil {
			return err
		}
		dst.Username = trimmed
	case "password":
		if s == "" {
			dst.Password = secret.None()
		} else {
			dst.Password = secret.New(s)
		}
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, fullKey)
	}
	return nil
}
