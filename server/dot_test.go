package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/nxtrace/NTrace-core/trace"
	"github.com/nxtrace/NTrace-core/util"
)

func TestCustomDoTResolution(t *testing.T) {
	// SetFallbackRoots is process-wide and can only be called once.
	const child = "NEXTTRACE_TEST_DOT_ROOTS"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCustomDoTResolution$", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), child+"=1", "GODEBUG="+os.Getenv("GODEBUG")+",x509usefallbackroots=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	certSource := httptest.NewTLSServer(nil)
	cert := certSource.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certSource.Certificate())
	certSource.Close()
	x509.SetFallbackRoots(roots)

	const ip = "192.0.2.81"
	first := startLocalDoT(t, cert, "hop.first.test.")
	second := startLocalDoT(t, cert, "hop.second.test.")
	ips, err := util.ResolveTargetIPs(t.Context(), "host.example.test.", first)
	require.NoError(t, err)
	var addresses []string
	for _, address := range ips {
		addresses = append(addresses, address.String())
	}
	require.ElementsMatch(t, []string{ip, "2001:db8::81"}, addresses)
	geoIPs, err := util.LookupHostForGeoWithPolicy(t.Context(), "host.example.test.", util.NewGeoDNSPolicy(first, false))
	require.NoError(t, err)
	require.ElementsMatch(t, ips, geoIPs)

	originalRunner := traceRunMTRRawFn
	t.Cleanup(func() { traceRunMTRRawFn = originalRunner })
	traceRunMTRRawFn = func(ctx context.Context, _ trace.Method, cfg trace.Config, _ trace.MTRRawOptions, emit trace.MTRRawOnRecord) error {
		names, err := cfg.PTRResolver.LookupAddr(ctx, ip)
		if err != nil {
			return err
		}
		for _, name := range names {
			emit(trace.MTRRawRecord{IP: ip, Host: name})
		}
		return nil
	}

	sessions := []struct {
		server, want string
		resolver     *util.PTRResolver
	}{
		{server: first, want: "hop.first.test."},
		{server: second, want: "hop.second.test."},
	}
	t.Run("concurrent WebSocket MTR sessions", func(t *testing.T) {
		for i := range sessions {
			session := &sessions[i]
			t.Run(session.want, func(t *testing.T) {
				t.Parallel()
				setup, _, err := prepareWebsocketTrace(t.Context(), traceRequest{
					Mode: "mtr", Target: ip, DataProvider: "disable-geoip", DotServer: session.server,
				})
				require.NoError(t, err)
				require.True(t, setup.Config.RDNS)
				require.NotNil(t, setup.Config.PTRResolver)
				session.resolver = setup.Config.PTRResolver

				var names []string
				err = executeMTRRaw(t.Context(), &wsTraceSession{}, setup, trace.MTRRawOptions{HopInterval: time.Second}, func(record trace.MTRRawRecord) {
					names = append(names, record.Host)
				})
				require.NoError(t, err)
				require.Equal(t, []string{session.want}, names)
			})
		}
	})
	for _, session := range sessions {
		require.NotNil(t, session.resolver)
		names, err := session.resolver.LookupAddr(t.Context(), ip)
		require.NoError(t, err)
		require.Equal(t, []string{session.want}, names)
	}

	// The httptest certificate covers the loopback IP, but not the DNS name localhost.
	_, port, err := net.SplitHostPort(first)
	require.NoError(t, err)
	unverified := net.JoinHostPort("localhost", port)
	_, err = util.NewPTRResolver(unverified).LookupAddr(t.Context(), ip)
	require.ErrorContains(t, err, "x509")
}

func startLocalDoT(t *testing.T, cert tls.Certificate, ptrName string) string {
	t.Helper()
	listener, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	require.NoError(t, err)
	ready := make(chan struct{})
	server := &dns.Server{
		Listener:          listener,
		NotifyStartedFunc: func() { close(ready) },
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, query *dns.Msg) {
			reply := new(dns.Msg).SetReply(query)
			q := query.Question[0]
			header := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: 60}
			switch {
			case strings.EqualFold(q.Name, "host.example.test.") && q.Qtype == dns.TypeA:
				reply.Answer = []dns.RR{&dns.A{Hdr: header, A: net.ParseIP("192.0.2.81")}}
			case strings.EqualFold(q.Name, "host.example.test.") && q.Qtype == dns.TypeAAAA:
				reply.Answer = []dns.RR{&dns.AAAA{Hdr: header, AAAA: net.ParseIP("2001:db8::81")}}
			case q.Name == "81.2.0.192.in-addr.arpa." && q.Qtype == dns.TypePTR:
				reply.Answer = []dns.RR{&dns.PTR{Hdr: header, Ptr: ptrName}}
			default:
				reply.Rcode = dns.RcodeNameError
			}
			_ = w.WriteMsg(reply)
		}),
	}
	done := make(chan error, 1)
	go func() { done <- server.ActivateAndServe() }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("starting DoT server: %v", err)
	}
	t.Cleanup(func() {
		require.NoError(t, server.Shutdown())
		require.NoError(t, <-done)
	})
	return listener.Addr().String()
}
