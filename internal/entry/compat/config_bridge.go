package compat

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
)

var (
	// ErrConfigBridgeClosed indicates the backing runtime configuration bridge is unavailable or closed.
	ErrConfigBridgeClosed = errors.New("compat: config bridge closed")
	// ErrConfigForbidden indicates an unauthenticated caller attempted a privileged configuration mutation.
	ErrConfigForbidden = errors.New("compat: config change forbidden")
	// ErrConfigLocked indicates a configuration key is overridden by a higher-precedence layer (env/CLI).
	ErrConfigLocked = errors.New("compat: config locked")
	// ErrConfigReadOnly indicates a configuration key cannot be mutated at runtime.
	ErrConfigReadOnly = errors.New("compat: config field is read-only")
	// ErrConfigInvalid indicates an invalid configuration key or value.
	ErrConfigInvalid = errors.New("compat: invalid config value")
	// ErrConfigInvalidPath indicates an invalid filesystem path in a configuration mutation.
	ErrConfigInvalidPath = errors.New("compat: invalid config path")
)

// GlobalConfigSnapshot is a redacted, host-independent projection of runtime global configuration
// consumed symmetrically by aria2rpc, qbittorrent, and transmission.
type GlobalConfigSnapshot struct {
	Download             option.GlobalOptions
	Dir                  string
	TempDir              string
	DiskBufferBudget     option.ByteSize
	AllProxy             string
	NoProxy              []string
	LogLevel             string
	LogFile              string
	DNSServers           []string
	DisableIPv6          bool
	BTEnabled            bool
	BTListenPort         int
	BTEnableDHT          bool
	BTEnablePEX          bool
	BTEnableLPD          bool
	BTPeerIDPrefix       string
	BTUserAgent          string
	OnDownloadStart      string
	OnDownloadPause      string
	OnDownloadStop       string
	OnDownloadComplete   string
	OnDownloadError      string
	OnBTDownloadComplete string
}

// Clone returns a deep copy of s isolating all mutable slices.
func (s GlobalConfigSnapshot) Clone() GlobalConfigSnapshot {
	out := s
	out.Download = s.Download.Clone()
	out.NoProxy = slices.Clone(s.NoProxy)
	out.DNSServers = slices.Clone(s.DNSServers)
	return out
}

// GlobalConfigPatch carries deterministically encoded canonical dotted-key config mutations
// aligned 1:1 with host config.AllFieldSpecs() keys.
type GlobalConfigPatch struct {
	values map[string]jsontext.Value
}

// NewGlobalConfigPatch allocates an empty GlobalConfigPatch.
func NewGlobalConfigPatch() GlobalConfigPatch {
	return GlobalConfigPatch{values: make(map[string]jsontext.Value)}
}

// IsEmpty reports whether p contains no mutations.
func (p GlobalConfigPatch) IsEmpty() bool {
	return len(p.values) == 0
}

// Len returns the number of keys staged in p.
func (p GlobalConfigPatch) Len() int {
	return len(p.values)
}

// Keys returns the staged canonical dotted keys in sorted ascending order.
func (p GlobalConfigPatch) Keys() []string {
	if len(p.values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(p.values))
	for k := range p.values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Get returns a defensive copy of the raw JSON value staged for key.
func (p GlobalConfigPatch) Get(key string) (jsontext.Value, bool) {
	v, ok := p.values[key]
	if !ok {
		return nil, false
	}
	return slices.Clone(v), true
}

// Values returns a deep-cloned map of all staged key/value pairs.
func (p GlobalConfigPatch) Values() map[string]jsontext.Value {
	if len(p.values) == 0 {
		return map[string]jsontext.Value{}
	}
	out := make(map[string]jsontext.Value, len(p.values))
	for k, v := range p.values {
		out[k] = slices.Clone(v)
	}
	return out
}

// Clone returns a deep copy of p isolating the underlying map and raw JSON buffers.
func (p GlobalConfigPatch) Clone() GlobalConfigPatch {
	if len(p.values) == 0 {
		return GlobalConfigPatch{}
	}
	return GlobalConfigPatch{values: p.Values()}
}

func (p *GlobalConfigPatch) setEncoded(key string, val any) error {
	if p == nil {
		return fmt.Errorf("%w: nil patch", ErrConfigInvalid)
	}
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || hasASCIIControlChar(trimmed) {
		return fmt.Errorf("%w: invalid config key %q", ErrConfigInvalid, redact.Text(key))
	}
	raw, err := jsonv2.Marshal(val, jsonv2.Deterministic(true))
	if err != nil {
		return fmt.Errorf("%w: encode %s: %s", ErrConfigInvalid, trimmed, redact.Text(err.Error()))
	}
	if p.values == nil {
		p.values = make(map[string]jsontext.Value)
	}
	p.values[trimmed] = jsontext.Value(raw)
	return nil
}

func (p *GlobalConfigPatch) SetString(key, val string) error {
	return p.setEncoded(key, val)
}

func (p *GlobalConfigPatch) SetBool(key string, val bool) error {
	return p.setEncoded(key, val)
}

func (p *GlobalConfigPatch) SetInt(key string, val int) error {
	return p.setEncoded(key, val)
}

func (p *GlobalConfigPatch) SetFloat(key string, val float64) error {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return fmt.Errorf("%w: %s must be finite", ErrConfigInvalid, redact.Text(key))
	}
	return p.setEncoded(key, val)
}

func (p *GlobalConfigPatch) SetStringSlice(key string, vals []string) error {
	if vals == nil {
		vals = []string{}
	}
	return p.setEncoded(key, vals)
}

func (p *GlobalConfigPatch) SetByteRate(key string, val option.ByteRate) error {
	return p.setEncoded(key, val)
}

func (p *GlobalConfigPatch) SetByteSize(key string, val option.ByteSize) error {
	return p.setEncoded(key, val)
}

func (p *GlobalConfigPatch) SetDuration(key string, val algebraic.Duration) error {
	if val.IsNegative() {
		return fmt.Errorf("%w: %s duration must be non-negative", ErrConfigInvalid, redact.Text(key))
	}
	return p.setEncoded(key, val)
}

func (p *GlobalConfigPatch) SetSeedTime(key string, val option.SeedTime) error {
	if !val.IsValid() {
		return fmt.Errorf("%w: %s has invalid seed_time", ErrConfigInvalid, redact.Text(key))
	}
	return p.setEncoded(key, val)
}

// GlobalConfigBridge mediates global configuration reads and single-transaction mutations
// between compatibility plugins and the host configuration reloader.
type GlobalConfigBridge interface {
	Snapshot(ctx context.Context) (GlobalConfigSnapshot, error)
	ApplyPatch(ctx context.Context, patch GlobalConfigPatch, temporary, callerAuthenticated bool) error
}
