package config

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
)

//kakera:opaque
type SparseLayer struct {
	values map[string]jsontext.Value
}

func NewSparseLayer() SparseLayer {
	return SparseLayer{
		values: make(map[string]jsontext.Value),
	}
}

func FromRawMap(raw map[string]jsontext.Value) (SparseLayer, error) {
	if len(raw) == 0 {
		return NewSparseLayer(), nil
	}
	layer := SparseLayer{
		values: make(map[string]jsontext.Value, len(raw)),
	}
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		if err := layer.Set(key, raw[key]); err != nil {
			return SparseLayer{}, err
		}
	}
	return layer, nil
}

func (s SparseLayer) Get(key string) (jsontext.Value, bool) {
	v, ok := s.values[key]
	if !ok {
		return nil, false
	}
	return slices.Clone(v), true
}

func (s *SparseLayer) Set(key string, val jsontext.Value) error {
	if s == nil {
		return fmt.Errorf("%w: nil SparseLayer", ErrInvalidConfig)
	}
	cloned, err := validateSparseEntry(key, val)
	if err != nil {
		return err
	}
	if s.values == nil {
		s.values = make(map[string]jsontext.Value)
	}
	s.values[key] = cloned
	return nil
}

func (s *SparseLayer) SetSecret(key string, box secret.Box) error {
	if s == nil {
		return fmt.Errorf("%w: nil SparseLayer", ErrInvalidConfig)
	}
	spec, ok := LookupFieldSpec(key)
	if !ok || spec.SecretKind != SecretScalar {
		return fmt.Errorf("%w: config key %q is not a scalar secret field", ErrInvalidConfig, redact.Text(key))
	}
	plain, _ := box.Reveal()
	encoded, err := jsonv2.Marshal(plain)
	if err != nil {
		return fmt.Errorf("%w: encode secret for config key %q", ErrInvalidConfig, key)
	}
	if s.values == nil {
		s.values = make(map[string]jsontext.Value)
	}
	s.values[key] = jsontext.Value(encoded)
	return nil
}

func (s *SparseLayer) Delete(key string) {
	if s == nil {
		return
	}
	delete(s.values, key)
}

func (s SparseLayer) Has(key string) bool {
	_, ok := s.values[key]
	return ok
}

func (s SparseLayer) Len() int {
	return len(s.values)
}

func (s SparseLayer) Keys() []string {
	return slices.Sorted(maps.Keys(s.values))
}

func (s SparseLayer) Clone() SparseLayer {
	if len(s.values) == 0 {
		return SparseLayer{}
	}
	cp := make(map[string]jsontext.Value, len(s.values))
	for k, v := range s.values {
		cp[k] = slices.Clone(v)
	}
	return SparseLayer{values: cp}
}

func (s SparseLayer) String() string {
	return "SparseLayer[" + strings.Join(s.Keys(), " ") + "]"
}

func (s SparseLayer) GoString() string {
	return s.String()
}

func validateSparseEntry(key string, val jsontext.Value) (jsontext.Value, error) {
	if _, ok := LookupFieldSpec(key); !ok {
		return nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, redact.Text(key))
	}
	if !val.IsValid() {
		return nil, fmt.Errorf("%w: config key %q has invalid JSON value", ErrInvalidConfig, key)
	}
	if val.Kind() == 'n' {
		return nil, fmt.Errorf("%w: config key %q must not be null", ErrInvalidConfig, key)
	}
	return slices.Clone(val), nil
}
