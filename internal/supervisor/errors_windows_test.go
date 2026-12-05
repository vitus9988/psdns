//go:build windows

package supervisor

import (
	"net"
	"os"
	"strings"
	"testing"
)

// TestClassifyBindErrWSA feeds the exact error chain a Windows bind produces
// (OpError → SyscallError("bind") → WSA errno), which the portable syscall
// constants never matched.
func TestClassifyBindErrWSA(t *testing.T) {
	wrap := func(network string, errno error) error {
		return &net.OpError{Op: "listen", Net: network, Err: os.NewSyscallError("bind", errno)}
	}
	cases := []struct {
		name, kind, addr string
		err              error
		match, exclude   string
	}{
		{"in use", KindDNS, "127.0.0.1:53", wrap("udp", wsaeaddrinuse), "이미 쓰고 있어요", "Only one usage"},
		{"access denied on 53", KindDNS, "127.0.0.1:53", wrap("tcp", wsaeacces), "예약", "관리자"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyBindErrWith(tc.kind, tc.addr, tc.err, noOwner)
			if !strings.Contains(got, tc.match) || strings.Contains(got, tc.exclude) {
				t.Fatalf("got %q, want %q and not %q", got, tc.match, tc.exclude)
			}
		})
	}
}
