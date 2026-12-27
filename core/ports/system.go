package ports

import (
	"context"
	"io"
	"net/netip"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
)

type Timer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(d time.Duration) bool
}

type Clock interface {
	Now() time.Time
	Since(t time.Time) time.Duration
	NewTimer(d time.Duration) Timer
	Sleep(ctx context.Context, d time.Duration) error
}

type Entropy interface {
	io.Reader
}

type EnvPort interface {
	LookupEnv(key string) (string, bool)
	Environ() []string
}

type DNSResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]netip.Addr, error)
}

//kakera:failclosed
type ProxyKind uint8

const (
	ProxyKindInvalid ProxyKind = iota
	ProxyKindDirect
	ProxyKindHTTP
	ProxyKindHTTPS
	ProxyKindSOCKS5
)

func AllProxyKinds() []ProxyKind {
	return []ProxyKind{ProxyKindDirect, ProxyKindHTTP, ProxyKindHTTPS, ProxyKindSOCKS5}
}

func (k ProxyKind) IsValid() bool {
	switch k {
	case ProxyKindDirect, ProxyKindHTTP, ProxyKindHTTPS, ProxyKindSOCKS5:
		return true
	default:
		return false
	}
}

func (k ProxyKind) String() string {
	switch k {
	case ProxyKindDirect:
		return "direct"
	case ProxyKindHTTP:
		return "http"
	case ProxyKindHTTPS:
		return "https"
	case ProxyKindSOCKS5:
		return "socks5"
	default:
		return "invalid"
	}
}

type ProxyTarget struct {
	Kind     ProxyKind
	Address  string
	Username string
	Password secret.Box
}

func (t ProxyTarget) Equal(other ProxyTarget) bool {
	if t.Kind != other.Kind || t.Address != other.Address || t.Username != other.Username {
		return false
	}
	return (!t.Password.IsValid() && !other.Password.IsValid()) || t.Password.Equal(other.Password)
}

func (t ProxyTarget) IsValid() bool {
	switch t.Kind {
	case ProxyKindDirect:
		return true
	case ProxyKindHTTP, ProxyKindHTTPS, ProxyKindSOCKS5:
		return t.Address != ""
	default:
		return false
	}
}

func (t ProxyTarget) String() string {
	switch t.Kind {
	case ProxyKindDirect:
		return "direct"
	case ProxyKindHTTP, ProxyKindHTTPS, ProxyKindSOCKS5:
		if t.Address == "" {
			return "invalid"
		}
		addr := redact.ProxyURL(t.Address)
		if t.Username != "" || t.Password.IsValid() {
			return t.Kind.String() + "://" + redact.Placeholder + "@" + addr
		}
		return t.Kind.String() + "://" + addr
	default:
		return "invalid"
	}
}

type ProxyRouter interface {
	Route(ctx context.Context, targetURL string) (ProxyTarget, error)
}
