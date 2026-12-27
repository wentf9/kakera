package sys

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

var _ ports.DNSResolver = (*SystemDNSResolver)(nil)

type SystemDNSResolver struct {
	resolver *net.Resolver
}

func NewSystemDNSResolver() *SystemDNSResolver {
	return &SystemDNSResolver{resolver: net.DefaultResolver}
}

func NewSystemDNSResolverWith(r *net.Resolver) *SystemDNSResolver {
	if r == nil {
		r = net.DefaultResolver
	}
	return &SystemDNSResolver{resolver: r}
}

func (d *SystemDNSResolver) LookupIPAddr(ctx context.Context, host string) ([]netip.Addr, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if strings.ContainsAny(host, "\x00\r\n") {
		return nil, fmt.Errorf("%w: invalid host %q", ports.ErrInvalidArgument, redact.Text(host))
	}
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: invalid host %q", ports.ErrInvalidArgument, redact.Text(host))
	}
	r := net.DefaultResolver
	if d != nil && d.resolver != nil {
		r = d.resolver
	}
	addrs, err := r.LookupNetIP(ctx, "ip", trimmed)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("sys: dns lookup %q: %w", redact.Text(trimmed), ctxErr)
		}
		return nil, fmt.Errorf("sys: dns lookup %q: %s", redact.Text(trimmed), redact.Text(err.Error()))
	}
	out := make([]netip.Addr, len(addrs))
	for i, a := range addrs {
		out[i] = a.Unmap()
	}
	return out, nil
}
