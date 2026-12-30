package dnssrv_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/vitus9988/psdns/internal/dnssrv"
	"github.com/vitus9988/psdns/internal/doh"
)

// freeDualPort returns a loopback address whose port is verified bindable on
// both UDP and TCP. Windows (Hyper-V/WinNAT) maintains separate excluded
// ephemeral port ranges for UDP and TCP, so probing only one protocol can pick
// a port that fails WSAEACCES on the other.
func freeDualPort(t *testing.T) string {
	t.Helper()
	var lastErr error
	for i := 0; i < 32; i++ {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("ListenPacket: %v", err)
		}
		addr := pc.LocalAddr().String()
		ln, err := net.Listen("tcp", addr)
		_ = pc.Close()
		if err != nil {
			lastErr = err
			continue
		}
		_ = ln.Close()
		return addr
	}
	t.Fatalf("could not find a port bindable on both UDP and TCP: %v", lastErr)
	return ""
}

// occupyTCPWithFreeUDP binds an ephemeral TCP listener whose port is also
// verified bindable on UDP, then leaves only TCP occupied. Skipping UDP-blocked
// ports avoids Windows Hyper-V/WinNAT excluded UDP range flakes (WSAEACCES) so
// tests deterministically reach the TCP bind failure path.
func occupyTCPWithFreeUDP(t *testing.T) (net.Listener, string) {
	t.Helper()
	var lastErr error
	for i := 0; i < 32; i++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp: %v", err)
		}
		addr := ln.Addr().String()
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			lastErr = err
			_ = ln.Close()
			continue
		}
		_ = pc.Close()
		return ln, addr
	}
	t.Fatalf("could not find an occupied TCP port with free UDP: %v", lastErr)
	return nil, ""
}

// newMockDoH stands up an httptest DoH server that answers every A query with
// answerIP and returns a client pointed at it.
func newMockDoH(t *testing.T, answerIP string) *doh.Client {
	t.Helper()
	dohSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		q := new(dns.Msg)
		if err := q.Unpack(body); err != nil || len(q.Question) == 0 {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		resp := new(dns.Msg)
		resp.SetReply(q)
		resp.Answer = append(resp.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
			A:   net.ParseIP(answerIP),
		})
		packed, _ := resp.Pack()
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(packed)
	}))
	t.Cleanup(dohSrv.Close)

	c, err := doh.New(dohSrv.URL+"/dns-query", "", 5*time.Second)
	if err != nil {
		t.Fatalf("doh.New: %v", err)
	}
	return c
}

// TestServerRoundTrip starts the real UDP+TCP server, backs it with a mock DoH,
// and performs genuine queries end-to-end over both transports through
// ListenAndServe (RFC 1035 §4.2 requires the server answer on UDP and TCP).
func TestServerRoundTrip(t *testing.T) {
	const want = "198.51.100.42"

	addr := freeDualPort(t)
	srv := dnssrv.New(newMockDoH(t, want), addr, 5*time.Second)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	t.Cleanup(func() { _ = srv.Shutdown() })

	for _, proto := range []string{"udp", "tcp"} {
		t.Run(proto, func(t *testing.T) {
			q := new(dns.Msg)
			q.SetQuestion("example.com.", dns.TypeA)
			q.Id = 0xABCD
			cl := &dns.Client{Net: proto, Timeout: 2 * time.Second}

			// Poll until the listener is up and answering.
			var resp *dns.Msg
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				r, _, err := cl.Exchange(q, addr)
				if err == nil && r != nil {
					resp = r
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if resp == nil {
				t.Fatalf("no response from %s server at %s", proto, addr)
			}
			if resp.Id != q.Id {
				t.Fatalf("%s: response Id = %#x, want %#x", proto, resp.Id, q.Id)
			}
			var got string
			for _, rr := range resp.Answer {
				if a, ok := rr.(*dns.A); ok {
					got = a.A.String()
				}
			}
			if got != want {
				t.Fatalf("%s: answer = %q, want %q", proto, got, want)
			}
		})
	}
}

// TestListenAndServeReleasesUDPOnTCPBindError verifies that a bind failure on one
// protocol cleans up the socket already opened for the other instead of leaving
// it orphaned. We occupy a TCP port, point the server at it, and confirm
// ListenAndServe returns the bind error and the UDP port is free afterwards.
func TestListenAndServeReleasesUDPOnTCPBindError(t *testing.T) {
	ln, addr := occupyTCPWithFreeUDP(t)
	defer func() { _ = ln.Close() }()

	dohClient, err := doh.New("https://1.1.1.1/dns-query", "", time.Second)
	if err != nil {
		t.Fatalf("doh.New: %v", err)
	}
	srv := dnssrv.New(dohClient, addr, time.Second)

	if err := srv.ListenAndServe(); err == nil {
		_ = srv.Shutdown()
		t.Fatal("expected TCP bind error, got nil")
	}
	// The UDP socket bound first must have been closed when the TCP bind failed.
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Fatalf("UDP port not released after TCP bind failure (orphaned): %v", err)
	}
	_ = pc.Close()
}

func TestStartEphemeralPortAndShutdown(t *testing.T) {
	const want = "198.51.100.99"
	srv := dnssrv.New(newMockDoH(t, want), "127.0.0.1:0", 5*time.Second)
	bound, err := srv.Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown() })
	if bound == "" || bound == "127.0.0.1:0" {
		t.Fatalf("Start bound = %q, want resolved port", bound)
	}

	for _, proto := range []string{"udp", "tcp"} {
		q := new(dns.Msg)
		q.SetQuestion("example.com.", dns.TypeA)
		cl := &dns.Client{Net: proto, Timeout: 2 * time.Second}
		resp, _, err := cl.Exchange(q, bound)
		if err != nil || len(resp.Answer) == 0 {
			t.Fatalf("%s exchange via Start() failed: resp=%v err=%v", proto, resp, err)
		}
	}

	if err := srv.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := srv.Start(); err == nil {
		t.Fatal("Start after Shutdown must fail")
	}
}
