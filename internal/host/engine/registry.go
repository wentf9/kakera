package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	ErrInvalidRegistry     = errors.New("engine: invalid protocol registry")
	ErrDuplicateProtocol   = errors.New("engine: duplicate protocol")
	ErrUnsupportedProtocol = errors.New("engine: unsupported protocol")
	ErrUnsupportedURI      = errors.New("engine: unsupported URI")
)

//kakera:opaque
//kakera:failclosed
type Registry struct {
	ordered    []ports.ProtocolEngine
	byProtocol map[task.Protocol]ports.ProtocolEngine
	valid      bool
}

func NewRegistry(engines ...ports.ProtocolEngine) (*Registry, error) {
	if len(engines) == 0 {
		return nil, fmt.Errorf("%w: %w: at least one protocol engine is required", ErrInvalidRegistry, ports.ErrInvalidArgument)
	}
	ordered := make([]ports.ProtocolEngine, 0, len(engines))
	byProto := make(map[task.Protocol]ports.ProtocolEngine, len(engines))
	for i, eng := range engines {
		if eng == nil {
			return nil, fmt.Errorf("%w: %w: engines[%d] is nil", ErrInvalidRegistry, ports.ErrInvalidArgument, i)
		}
		proto := eng.Protocol()
		if !proto.IsValid() {
			return nil, fmt.Errorf("%w: %w: engines[%d] has invalid protocol %v", ErrInvalidRegistry, ports.ErrInvalidArgument, i, proto)
		}
		if _, exists := byProto[proto]; exists {
			return nil, fmt.Errorf("%w: protocol %s already registered", ErrDuplicateProtocol, proto)
		}
		ordered = append(ordered, eng)
		byProto[proto] = eng
	}
	return &Registry{
		ordered:    ordered,
		byProtocol: byProto,
		valid:      true,
	}, nil
}

func (r *Registry) IsValid() bool {
	return r != nil && r.valid
}

func (r *Registry) MatchURI(uri string) (ports.ProtocolEngine, error) {
	if !r.IsValid() {
		return nil, ErrInvalidRegistry
	}
	if err := validateRoutingURI(uri); err != nil {
		return nil, err
	}
	for _, eng := range r.ordered {
		if eng.CanHandle(uri) {
			return eng, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrUnsupportedURI, redact.URL(uri))
}

func (r *Registry) ByProtocol(p task.Protocol) (ports.ProtocolEngine, error) {
	if !r.IsValid() {
		return nil, ErrInvalidRegistry
	}
	if !p.IsValid() {
		return nil, fmt.Errorf("%w: %w: invalid protocol %v", ErrUnsupportedProtocol, ports.ErrInvalidArgument, p)
	}
	eng, ok := r.byProtocol[p]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, p)
	}
	return eng, nil
}

func (r *Registry) Engines() []ports.ProtocolEngine {
	if !r.IsValid() {
		return nil
	}
	return slices.Clone(r.ordered)
}

func validateRoutingURI(uri string) error {
	if uri == "" || strings.TrimSpace(uri) != uri {
		return fmt.Errorf("%w: URI must be non-empty and trimmed", ports.ErrInvalidArgument)
	}
	if strings.ContainsAny(uri, "\x00\r\n") {
		return fmt.Errorf("%w: URI contains forbidden control characters", ports.ErrInvalidArgument)
	}
	return nil
}
