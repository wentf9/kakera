package aria2rpc

import (
	"fmt"

	"github.com/wentf9/kakera/core/domain/option"
)

const MaxReadOnlyGlobalOptionValueLen = 4096

func sanitizeReadOnlyGlobalOptions(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if err := validateReadOnlyGlobalOption(k, v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func validateReadOnlyGlobalOption(key, value string) error {
	if hasASCIIControlChar(key) || hasASCIIControlChar(value) {
		return fmt.Errorf("%w: ReadOnlyGlobalOptions contains control characters", ErrInvalidConfig)
	}
	if len(value) > MaxReadOnlyGlobalOptionValueLen {
		return fmt.Errorf("%w: ReadOnlyGlobalOptions value for %q exceeds %d bytes", ErrInvalidConfig, key, MaxReadOnlyGlobalOptionValueLen)
	}
	if isForbiddenCredentialKey(key) {
		return fmt.Errorf("%w: ReadOnlyGlobalOptions key %q is forbidden", ErrInvalidConfig, key)
	}
	if option.IsFirstClassKey(key) {
		return fmt.Errorf("%w: ReadOnlyGlobalOptions key %q is a first-class option", ErrInvalidConfig, key)
	}
	if !option.IsReadOnlyRuntimeKey(key) {
		return fmt.Errorf("%w: ReadOnlyGlobalOptions key %q is not allowlisted", ErrInvalidConfig, key)
	}
	return nil
}

func hasASCIIControlChar(s string) bool {
	for i := range len(s) {
		if b := s[i]; b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func mergeReadOnlyGlobalOptions(out, readOnly map[string]string) {
	for k, v := range readOnly {
		out[k] = v
	}
}
