package config

import (
	"encoding/json/jsontext"
	"fmt"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
)

const (
	maxCompatPathPrefixBytes = 128
	maxCompatUsernameBytes   = 128
)

type CompatConfig struct {
	QBittorrent  CompatProtocolConfig
	Transmission CompatProtocolConfig
}

type CompatProtocolConfig struct {
	Enabled    bool
	PathPrefix string
	Username   string
	Password   secret.Box
}

func ValidateCompatPathPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	if hasControlChars(prefix) {
		return fmt.Errorf("%w: path_prefix must not contain control characters", ErrInvalidConfig)
	}
	if len(prefix) > maxCompatPathPrefixBytes {
		return fmt.Errorf("%w: path_prefix exceeds %d bytes", ErrInvalidConfig, maxCompatPathPrefixBytes)
	}
	if !strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("%w: path_prefix %q must start with '/' and not end with '/'", ErrInvalidConfig, redact.Text(prefix))
	}
	for seg := range strings.SplitSeq(prefix[1:], "/") {
		if !isValidCompatPathSegment(seg) {
			return fmt.Errorf("%w: path_prefix %q contains invalid path segment", ErrInvalidConfig, redact.Text(prefix))
		}
	}
	lower := strings.ToLower(prefix)
	for _, reserved := range [5]string{"/jsonrpc", "/healthz", "/metrics", "/debug", "/api"} {
		if lower == reserved || strings.HasPrefix(lower, reserved+"/") {
			return fmt.Errorf("%w: path_prefix %q conflicts with reserved route %q", ErrInvalidConfig, redact.Text(prefix), reserved)
		}
	}
	return nil
}

func isValidCompatPathSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	for i := range len(seg) {
		b := seg[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlphaNum && b != '-' && b != '_' && b != '.' && b != '~' {
			return false
		}
	}
	return true
}

func compatMountPathsOverlap(qbPrefix, trPrefix string) bool {
	qbMount := strings.ToLower(qbPrefix) + "/api/v2"
	trMount := strings.ToLower(trPrefix) + "/transmission/rpc"
	return qbMount == trMount || strings.HasPrefix(qbMount, trMount+"/") || strings.HasPrefix(trMount, qbMount+"/")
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

func applyYAMLCompat(dst *CompatConfig, src *YAMLCompatConfig) error {
	if err := applyYAMLCompatProtocol("compat.qbittorrent", &dst.QBittorrent, &src.QBittorrent); err != nil {
		return err
	}
	return applyYAMLCompatProtocol("compat.transmission", &dst.Transmission, &src.Transmission)
}

func applyYAMLCompatProtocol(prefix string, dst *CompatProtocolConfig, src *YAMLCompatProtocolConfig) error {
	if src.Enabled != nil {
		dst.Enabled = *src.Enabled
	}
	if src.PathPrefix != "" {
		if hasControlChars(src.PathPrefix) {
			return fmt.Errorf("%w: %s.path_prefix must not contain control characters", ErrInvalidConfig, prefix)
		}
		dst.PathPrefix = src.PathPrefix
	}
	if src.Username != nil {
		trimmed, err := normalizeCompatUsername(prefix+".username", *src.Username)
		if err != nil {
			return err
		}
		dst.Username = trimmed
	}
	if src.Password != "" {
		if hasControlChars(src.Password) {
			return fmt.Errorf("%w: %s.password must not contain control characters", ErrInvalidConfig, prefix)
		}
		dst.Password = secret.New(src.Password)
	}
	return nil
}

func validateCompatConfig(c *CompatConfig) error {
	if err := validateCompatProtocolConfig("compat.qbittorrent", &c.QBittorrent); err != nil {
		return err
	}
	if err := validateCompatProtocolConfig("compat.transmission", &c.Transmission); err != nil {
		return err
	}
	if c.QBittorrent.Enabled && c.Transmission.Enabled &&
		compatMountPathsOverlap(c.QBittorrent.PathPrefix, c.Transmission.PathPrefix) {
		return fmt.Errorf("%w: compat.qbittorrent.path_prefix and compat.transmission.path_prefix mount paths collide", ErrInvalidConfig)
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

func applyCompatKey(dst *CompatConfig, spec FieldSpec, raw jsontext.Value) error {
	proto, field, ok := strings.Cut(strings.TrimPrefix(spec.Key, "compat."), ".")
	if !ok {
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
	var target *CompatProtocolConfig
	switch proto {
	case "qbittorrent":
		target = &dst.QBittorrent
	case "transmission":
		target = &dst.Transmission
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
	return applyCompatProtocolKey(target, field, spec.Key, raw)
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
