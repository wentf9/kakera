package engine_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/engine"
	"go.uber.org/goleak"
)

type stubEngine struct {
	proto    task.Protocol
	prefixes []string
}

func (s *stubEngine) Protocol() task.Protocol { return s.proto }

func (s *stubEngine) CanHandle(uri string) bool {
	lower := strings.ToLower(uri)
	for _, p := range s.prefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

func (s *stubEngine) Start(
	_ context.Context,
	_ *task.Task,
	_ option.EffectiveTaskOptions,
	_ ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	return nil, errors.New("stub: not implemented")
}

func TestRegistryZeroValueFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero engine.Registry
	if zero.IsValid() {
		t.Fatal("zero-value Registry.IsValid() = true, want false")
	}
	if got := zero.Engines(); got != nil {
		t.Fatalf("zero-value Registry.Engines() = %v, want nil", got)
	}
	if _, err := zero.MatchURI("https://example.com/file.bin"); !errors.Is(err, engine.ErrInvalidRegistry) {
		t.Fatalf("zero-value MatchURI err = %v, want ErrInvalidRegistry", err)
	}
	if _, err := zero.ByProtocol(task.ProtocolHTTP); !errors.Is(err, engine.ErrInvalidRegistry) {
		t.Fatalf("zero-value ByProtocol err = %v, want ErrInvalidRegistry", err)
	}

	var nilReg *engine.Registry
	if nilReg.IsValid() {
		t.Fatal("nil Registry.IsValid() = true, want false")
	}
	if _, err := nilReg.MatchURI("https://example.com/file.bin"); !errors.Is(err, engine.ErrInvalidRegistry) {
		t.Fatalf("nil MatchURI err = %v, want ErrInvalidRegistry", err)
	}
	if _, err := nilReg.ByProtocol(task.ProtocolHTTP); !errors.Is(err, engine.ErrInvalidRegistry) {
		t.Fatalf("nil ByProtocol err = %v, want ErrInvalidRegistry", err)
	}
}

func TestNewRegistryValidationAndDeduplication(t *testing.T) {
	defer goleak.VerifyNone(t)

	httpEng := &stubEngine{proto: task.ProtocolHTTP, prefixes: []string{"http://", "https://"}}
	httpDup := &stubEngine{proto: task.ProtocolHTTP, prefixes: []string{"http://"}}
	invalidEng := &stubEngine{proto: task.ProtocolInvalid, prefixes: []string{"http://"}}

	if _, err := engine.NewRegistry(); !errors.Is(err, engine.ErrInvalidRegistry) || !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("NewRegistry() err = %v, want ErrInvalidRegistry+ErrInvalidArgument", err)
	}
	if _, err := engine.NewRegistry(nil); !errors.Is(err, engine.ErrInvalidRegistry) {
		t.Fatalf("NewRegistry(nil) err = %v, want ErrInvalidRegistry", err)
	}
	if _, err := engine.NewRegistry(httpEng, nil); !errors.Is(err, engine.ErrInvalidRegistry) {
		t.Fatalf("NewRegistry(http, nil) err = %v, want ErrInvalidRegistry", err)
	}
	if _, err := engine.NewRegistry(invalidEng); !errors.Is(err, engine.ErrInvalidRegistry) {
		t.Fatalf("NewRegistry(invalidProto) err = %v, want ErrInvalidRegistry", err)
	}
	if _, err := engine.NewRegistry(httpEng, httpDup); !errors.Is(err, engine.ErrDuplicateProtocol) {
		t.Fatalf("NewRegistry(duplicate) err = %v, want ErrDuplicateProtocol", err)
	}
}

func TestRegistryMatchByProtocolAndDefensiveCopy(t *testing.T) {
	defer goleak.VerifyNone(t)

	hlsEng := &stubEngine{proto: task.ProtocolHLS, prefixes: []string{"https://cdn.example/live.m3u8"}}
	httpEng := &stubEngine{proto: task.ProtocolHTTP, prefixes: []string{"http://", "https://"}}
	btEng := &stubEngine{proto: task.ProtocolBitTorrent, prefixes: []string{"magnet:?"}}

	reg, err := engine.NewRegistry(hlsEng, httpEng, btEng)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if !reg.IsValid() {
		t.Fatal("reg.IsValid() = false, want true")
	}

	t.Run("registration_order_precedence", func(t *testing.T) {
		assertRegistryMatchOrder(t, reg, hlsEng, httpEng, btEng)
	})
	t.Run("unmatched_uri_fails_closed_and_redacts_secrets", func(t *testing.T) {
		assertRegistryUnmatchedURIRedacts(t, reg)
	})
	t.Run("malformed_uri_fails_closed", func(t *testing.T) {
		assertRegistryMalformedURIsFailClosed(t, reg)
	})
	t.Run("by_protocol_lookup", func(t *testing.T) {
		assertRegistryByProtocol(t, reg, httpEng, btEng)
	})
	t.Run("unregistered_protocol_fails_closed", func(t *testing.T) {
		assertRegistryUnregisteredProtocol(t, httpEng)
	})
	t.Run("engines_preserves_order_and_defensive_copy", func(t *testing.T) {
		assertRegistryEnginesDefensiveCopy(t, reg, hlsEng, httpEng, btEng)
	})
}

func assertRegistryMatchOrder(t *testing.T, reg *engine.Registry, hlsEng, httpEng, btEng ports.ProtocolEngine) {
	t.Helper()
	matched, err := reg.MatchURI("https://cdn.example/live.m3u8?k=1")
	if err != nil || matched != hlsEng {
		t.Fatalf("MatchURI(hls) = (%v, %v), want hlsEng", matched, err)
	}
	matched, err = reg.MatchURI("https://example.com/archive.tar.zst")
	if err != nil || matched != httpEng {
		t.Fatalf("MatchURI(http) = (%v, %v), want httpEng", matched, err)
	}
	matched, err = reg.MatchURI("magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567")
	if err != nil || matched != btEng {
		t.Fatalf("MatchURI(magnet) = (%v, %v), want btEng", matched, err)
	}
}

func assertRegistryUnmatchedURIRedacts(t *testing.T, reg *engine.Registry) {
	t.Helper()
	secretURI := "ftp://alice:supersecret@files.example/pub?token=tok123"
	_, err := reg.MatchURI(secretURI)
	if !errors.Is(err, engine.ErrUnsupportedURI) {
		t.Fatalf("MatchURI(ftp) err = %v, want ErrUnsupportedURI", err)
	}
	if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "tok123") {
		t.Fatalf("MatchURI error leaked credentials: %q", err.Error())
	}
}

func assertRegistryMalformedURIsFailClosed(t *testing.T, reg *engine.Registry) {
	t.Helper()
	for _, bad := range []string{"", " https://example.com/a", "https://example.com/a\n", "https://example.com/a\x00"} {
		if _, err := reg.MatchURI(bad); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Errorf("MatchURI(%q) err = %v, want ports.ErrInvalidArgument", bad, err)
		}
	}
}

func assertRegistryByProtocol(t *testing.T, reg *engine.Registry, httpEng, btEng ports.ProtocolEngine) {
	t.Helper()
	gotHTTP, err := reg.ByProtocol(task.ProtocolHTTP)
	if err != nil || gotHTTP != httpEng {
		t.Fatalf("ByProtocol(HTTP) = (%v, %v), want httpEng", gotHTTP, err)
	}
	gotBT, err := reg.ByProtocol(task.ProtocolBitTorrent)
	if err != nil || gotBT != btEng {
		t.Fatalf("ByProtocol(BT) = (%v, %v), want btEng", gotBT, err)
	}
	if _, err := reg.ByProtocol(task.ProtocolInvalid); !errors.Is(err, engine.ErrUnsupportedProtocol) || !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("ByProtocol(Invalid) err = %v, want ErrUnsupportedProtocol+ErrInvalidArgument", err)
	}
}

func assertRegistryUnregisteredProtocol(t *testing.T, httpEng ports.ProtocolEngine) {
	t.Helper()
	onlyHTTP, err := engine.NewRegistry(httpEng)
	if err != nil {
		t.Fatalf("NewRegistry(httpEng): %v", err)
	}
	if _, err := onlyHTTP.ByProtocol(task.ProtocolBitTorrent); !errors.Is(err, engine.ErrUnsupportedProtocol) {
		t.Fatalf("ByProtocol(unregistered BT) err = %v, want ErrUnsupportedProtocol", err)
	}
}

func assertRegistryEnginesDefensiveCopy(t *testing.T, reg *engine.Registry, hlsEng, httpEng, btEng ports.ProtocolEngine) {
	t.Helper()
	list := reg.Engines()
	if len(list) != 3 || list[0] != hlsEng || list[1] != httpEng || list[2] != btEng {
		t.Fatalf("Engines() = %v, want [hls http bt]", list)
	}
	list[0] = nil
	fresh := reg.Engines()
	if fresh[0] != hlsEng {
		t.Fatal("mutating returned Engines() slice corrupted Registry internal state")
	}
}
