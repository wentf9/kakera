package aria2rpc

import (
	"fmt"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/engine"
)

const (
	maxPeerIDPrefixLen      = 20
	maxPeerAgentLen         = 256
	maxListenPort           = 65535
	maxGlobalOptionValueLen = 4096
)

func hasASCIIControlChar(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

func parseRuntimeLogLevel(key string, val any) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	norm := strings.ToLower(strings.TrimSpace(s))
	if norm == "notice" {
		norm = "info"
	}
	switch norm {
	case "debug", "info", "warn", "error":
		return norm, nil
	default:
		return "", fmt.Errorf("%w: %s must be debug, info, notice, warn, or error", engine.ErrInvalidOption, key)
	}
}

func parseRuntimeLogPath(key string, val any) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", nil
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("%w: %s must not be whitespace-only", engine.ErrInvalidOption, key)
	}
	return s, nil
}

func parseRuntimeCSV(key string, val any, dropEmpty bool) ([]string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return nil, err
	}
	if hasASCIIControlChar(s) {
		return nil, fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if s == "" {
		return []string{}, nil
	}
	var tokens []string
	for part := range strings.SplitSeq(s, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			if dropEmpty {
				continue
			}
			return nil, fmt.Errorf("%w: %s must not contain empty entries", engine.ErrInvalidOption, key)
		}
		tokens = append(tokens, tok)
	}
	if len(strings.Join(tokens, ",")) > maxGlobalOptionValueLen {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", engine.ErrInvalidOption, key, maxGlobalOptionValueLen)
	}
	return tokens, nil
}

func parseRuntimeDiskCache(key string, val any) (option.ByteSize, error) {
	var zero option.ByteSize
	bs, err := optAsByteSize(key, val)
	if err != nil {
		return zero, err
	}
	if bs.Bytes() <= 0 {
		return zero, fmt.Errorf("%w: %s must be greater than 0", engine.ErrInvalidOption, key)
	}
	return bs, nil
}

func parseRuntimeListenPort(key string, val any) (int, error) {
	p, err := optAsInt(key, val)
	if err != nil {
		return 0, err
	}
	if p < 0 || p > maxListenPort {
		return 0, fmt.Errorf("%w: %s must be between 0 and %d", engine.ErrInvalidOption, key, maxListenPort)
	}
	return p, nil
}

func parseRuntimeBoundedString(key string, val any, maxLen int) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if len(s) == 0 || len(s) > maxLen {
		return "", fmt.Errorf("%w: %s length must be between 1 and %d bytes", engine.ErrInvalidOption, key, maxLen)
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("%w: %s must not be whitespace-only", engine.ErrInvalidOption, key)
	}
	return s, nil
}

func parseRuntimeHookScript(key string, val any) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", nil
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s must not be whitespace-only", engine.ErrInvalidOption, key)
	}
	return trimmed, nil
}
