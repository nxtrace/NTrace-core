package util

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeDoTServer(t *testing.T) {
	for input, want := range map[string]string{
		"":                      "",
		" CloudFlare ":          "cloudflare",
		"resolver":              "resolver:853",
		"dns.example.test":      "dns.example.test:853",
		"dns.example.test:8853": "dns.example.test:8853",
		"192.0.2.53":            "192.0.2.53:853",
		"2001:db8::53":          "[2001:db8::53]:853",
		"[2001:db8::53]":        "[2001:db8::53]:853",
		"[2001:db8::53]:8853":   "[2001:db8::53]:8853",
	} {
		got, err := NormalizeDoTServer(input)
		require.NoError(t, err, input)
		require.Equal(t, want, got, input)
	}
	for _, input := range []string{"https://example.test/dns-query", "dns.example.test:notaport", "[::1", "127.0.0.1:65536"} {
		_, err := NormalizeDoTServer(input)
		require.Errorf(t, err, "invalid server %q", input)
	}
}

func TestDefaultResolversUseSystemPolicy(t *testing.T) {
	require.Same(t, net.DefaultResolver, resolverFactory(""))
	require.Same(t, net.DefaultResolver, NewPTRResolver("").resolver)
}
