package util

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

const DoTServerHelp = "DoT resolver (dnssb, aliyun, dnspod, google, cloudflare, or host[:port], default port 853)"

// NormalizeDoTServer validates a preset or custom TLS endpoint. An empty value selects system DNS.
func NormalizeDoTServer(value string) (string, error) {
	server := strings.ToLower(strings.TrimSpace(value))
	switch server {
	case "", "dnssb", "aliyun", "dnspod", "google", "cloudflare":
		return server, nil
	}

	if ip, err := netip.ParseAddr(server); err == nil && ip.Zone() == "" {
		return net.JoinHostPort(ip.String(), "853"), nil
	}
	if strings.HasPrefix(server, "[") && strings.HasSuffix(server, "]") {
		if ip, err := netip.ParseAddr(server[1 : len(server)-1]); err == nil && ip.Is6() && ip.Zone() == "" {
			return net.JoinHostPort(ip.String(), "853"), nil
		}
	}
	host, port := server, "853"
	if strings.ContainsAny(server, ":[]") {
		var err error
		host, port, err = net.SplitHostPort(server)
		if err != nil {
			return "", fmt.Errorf("invalid DoT server %q: expected host[:port]", value)
		}
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return "", fmt.Errorf("invalid DoT server %q: port must be in 1–65535", value)
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" && (!strings.HasPrefix(server, "[") || ip.Is6()) {
		host = ip.String()
	} else if strings.HasPrefix(server, "[") || !validDoTHostname(host) {
		return "", fmt.Errorf("invalid DoT server %q: expected a DNS hostname or IP address", value)
	}
	return net.JoinHostPort(host, strconv.FormatUint(number, 10)), nil
}

func validDoTHostname(host string) bool {
	name := strings.TrimSuffix(host, ".")
	if len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// ResolverForDot returns a TLS resolver for a preset or custom endpoint, or nil for empty or invalid input.
func ResolverForDot(dotServer string) *net.Resolver {
	server, err := NormalizeDoTServer(dotServer)
	if err != nil || server == "" {
		return nil
	}
	switch server {
	case "dnssb":
		return DNSSB()
	case "aliyun":
		return Aliyun()
	case "dnspod":
		return Dnspod()
	case "google":
		return Google()
	case "cloudflare":
		return Cloudflare()
	}
	host, _, _ := net.SplitHostPort(server)
	return newDoTResolver(strings.TrimSuffix(host, "."), server)
}

func newDoTResolver(serverName string, addrs string) *net.Resolver {

	d := &net.Dialer{
		// 设置超时时间
		Timeout: 1000 * time.Millisecond,
	}

	tlsConfig := &tls.Config{
		// 设置 TLS Server Name 以确保证书能和域名对应
		ServerName: serverName,
	}
	return &net.Resolver{
		// 指定使用 Go Build-in 的 DNS Resolver 来解析
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := d.DialContext(ctx, "tcp", addrs)
			if err != nil {
				return nil, err
			}
			return tls.Client(conn, tlsConfig), nil
		},
	}
}
