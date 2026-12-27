package config

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
)

func ResolveLayers(stack LayerStack) (ResolvedConfig, error) {
	cfg := DefaultConfig()
	specs := AllFieldSpecs()
	sources := make(map[string]LayerSource, len(specs))
	for _, spec := range specs {
		sources[spec.Key] = SourceDefault
	}

	layers := []struct {
		src   LayerSource
		layer SparseLayer
	}{
		{SourceYAML, stack.YAML},
		{SourceDB, stack.DB},
		{SourceEnv, stack.Env},
		{SourceCLI, stack.CLI},
		{SourceRuntime, stack.Runtime},
	}
	for _, entry := range layers {
		if err := applySparseLayer(cfg, entry.layer, entry.src, sources); err != nil {
			return ResolvedConfig{}, err
		}
	}
	if err := cfg.Validate(); err != nil {
		return ResolvedConfig{}, err
	}
	return ResolvedConfig{
		Config:  cfg,
		Sources: sources,
	}, nil
}

func applySparseLayer(cfg *Config, layer SparseLayer, src LayerSource, sources map[string]LayerSource) error {
	if layer.Len() == 0 {
		return nil
	}
	for _, key := range layer.Keys() {
		spec, ok := LookupFieldSpec(key)
		if !ok {
			return fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, redact.Text(key))
		}
		if src == SourceDB && spec.Tier != FieldTier2App {
			return fmt.Errorf("%w: %s layer cannot set %s key %q", ErrInvalidConfig, src, spec.Tier, key)
		}
		raw, _ := layer.Get(key)
		if err := applySparseKey(cfg, layer, src, sources, spec, raw); err != nil {
			return err
		}
		sources[key] = src
	}
	return nil
}

func decodeSparseJSON[T any](raw jsontext.Value, key string, hasSecret bool, dst *T) error {
	if err := jsonv2.Unmarshal(raw, dst, jsonv2.RejectUnknownMembers(true)); err != nil {
		if hasSecret {
			return fmt.Errorf("%w: %s: invalid value", ErrInvalidConfig, key)
		}
		return fmt.Errorf("%w: %s: %s", ErrInvalidConfig, key, redact.Text(err.Error()))
	}
	return nil
}

func decodeTrimmedNoCtrl(raw jsontext.Value, key string, dst *string) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	if strings.ContainsAny(s, "\x00\r\n") {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	*dst = strings.TrimSpace(s)
	return nil
}

func decodeLowerTrimmed(raw jsontext.Value, key string, dst *string) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	*dst = strings.ToLower(strings.TrimSpace(s))
	return nil
}

func decodeByteSize(raw jsontext.Value, key string, dst *option.ByteSize) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	sz, err := option.ParseByteSize(strings.TrimSpace(s))
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, key, err)
	}
	*dst = sz
	return nil
}

func decodeSecretBox(raw jsontext.Value, key string, dst *secret.Box) error {
	var s string
	if err := decodeSparseJSON(raw, key, true, &s); err != nil {
		return err
	}
	if strings.ContainsAny(s, "\x00\r\n") {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	if s == "" {
		*dst = secret.None()
		return nil
	}
	*dst = secret.New(s)
	return nil
}

func decodeBTString(raw jsontext.Value, key string, trim bool, dst *string) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	if s == "" {
		*dst = ""
		return nil
	}
	if strings.ContainsAny(s, "\x00\r\n") {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, key)
	}
	if trim {
		*dst = trimmed
	} else {
		*dst = s
	}
	return nil
}

func decodeStringSlice(raw jsontext.Value, key string, dst *[]string) error {
	var s []string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	if len(s) == 0 {
		*dst = nil
		return nil
	}
	*dst = slices.Clone(s)
	return nil
}

func decodeFiniteFloat64(raw jsontext.Value, key string, dst *float64) error {
	var v float64
	if err := decodeSparseJSON(raw, key, false, &v); err != nil {
		return err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%w: %s must be finite", ErrInvalidConfig, key)
	}
	*dst = v
	return nil
}
