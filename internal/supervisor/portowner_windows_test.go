//go:build windows

package supervisor

import (
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
)

// TestPortOwnerFindsSelf binds sockets in this process and expects portOwner to
// read them back out of the OS owner tables — exercising the iphlpapi row
// layouts (IPv4/IPv6, UDP/TCP) and the PID→name snapshot for real.
func TestPortOwnerFindsSelf(t *testing.T) {
	pid := "PID " + strconv.Itoa(os.Getpid())
	exe := ""
	if p, err := os.Executable(); err == nil {
		exe = strings.ToLower(p[strings.LastIndexAny(p, `\/`)+1:])
	}

	check := func(t *testing.T, network, addr string) {
		t.Helper()
		got := portOwner(network, addr)
		if !strings.Contains(got, pid) {
			t.Fatalf("portOwner(%s, %s) = %q, want it to contain %q", network, addr, got, pid)
		}
		if exe != "" && !strings.Contains(strings.ToLower(got), exe) {
			t.Fatalf("portOwner(%s, %s) = %q, want process name %q", network, addr, got, exe)
		}
	}

	t.Run("udp4", func(t *testing.T) {
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pc.Close() }()
		check(t, "udp", pc.LocalAddr().String())
	})
	t.Run("tcp4", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		check(t, "tcp", ln.Addr().String())
		check(t, "", ln.Addr().String()) // unknown network: UDP then TCP
	})
	t.Run("udp6", func(t *testing.T) {
		pc, err := net.ListenPacket("udp6", "[::1]:0")
		if err != nil {
			t.Skipf("no IPv6 loopback: %v", err)
		}
		defer func() { _ = pc.Close() }()
		check(t, "udp", pc.LocalAddr().String())
	})
	t.Run("tcp6", func(t *testing.T) {
		ln, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skipf("no IPv6 loopback: %v", err)
		}
		defer func() { _ = ln.Close() }()
		check(t, "tcp", ln.Addr().String())
	})
	t.Run("wildcard holder", func(t *testing.T) {
		// A socket on 0.0.0.0 blocks 127.0.0.1 on the same port.
		pc, err := net.ListenPacket("udp4", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pc.Close() }()
		_, port, _ := net.SplitHostPort(pc.LocalAddr().String())
		check(t, "udp", net.JoinHostPort("127.0.0.1", port))
	})
}

func TestPortOwnerNoHolder(t *testing.T) {
	// Grab a free port, release it, then look it up.
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	_ = pc.Close()
	if got := portOwner("udp", addr); got != "" {
		t.Fatalf("portOwner(udp, %s) = %q for a free port, want empty", addr, got)
	}
}

func TestPortOwnerBadInput(t *testing.T) {
	for _, addr := range []string{"", "nonsense", "localhost:53", "127.0.0.1:0", "127.0.0.1:99999"} {
		if got := portOwner("udp", addr); got != "" {
			t.Errorf("portOwner(udp, %q) = %q, want empty", addr, got)
		}
	}
}
