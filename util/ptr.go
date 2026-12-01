package util

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
)

type addrLookupResolver interface {
	LookupAddr(ctx context.Context, addr string) ([]string, error)
}

// PTRResolver holds the upstream and successful PTR lookups for one trace session.
type PTRResolver struct {
	resolver addrLookupResolver
	cache    sync.Map
}

var systemPTRResolver = NewPTRResolver("")

// NewPTRResolver selects the system resolver for empty input and DoT otherwise.
func NewPTRResolver(dotServer string) *PTRResolver {
	if strings.TrimSpace(dotServer) == "" {
		return &PTRResolver{resolver: net.DefaultResolver}
	}
	resolver := ResolverForDot(dotServer)
	if resolver == nil {
		return &PTRResolver{}
	}
	return &PTRResolver{resolver: resolver}
}

func LookupAddr(addr string) ([]string, error) {
	return LookupAddrWithContext(context.Background(), addr)
}

func LookupAddrWithContext(ctx context.Context, addr string) ([]string, error) {
	return systemPTRResolver.LookupAddr(ctx, addr)
}

// LookupAddr returns cached or freshly resolved PTR names. A nil receiver uses system DNS.
func (r *PTRResolver) LookupAddr(ctx context.Context, addr string) ([]string, error) {
	if r == nil {
		r = systemPTRResolver
	}
	if hostname, ok := r.cache.Load(addr); ok {
		return []string{hostname.(string)}, nil
	}
	if r.resolver == nil {
		return nil, errors.New("invalid DoT server for PTR lookup")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	child, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	defer cancel()
	names, err := r.resolver.LookupAddr(child, addr)
	if err != nil {
		return nil, err
	}
	if len(names) > 0 {
		r.cache.Store(addr, names[0])
	}
	return names, nil
}
