package supervisor

import (
	"errors"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func noOwner(string, string) string { return "" }

func TestClassifyBindErr(t *testing.T) {
	// A privileged-port denial means "needs admin" only where the OS enforces
	// privileged ports; on Windows it is a reserved range or an exclusive bind.
	privMatch, privExclude := "관리자", ""
	if !lowPortsNeedAdmin {
		privMatch, privExclude = "예약", "관리자"
	}
	cases := []struct {
		name    string
		kind    string
		addr    string
		err     error
		owner   string // stubbed port-owner lookup result
		match   string
		exclude string // substring that must NOT appear
	}{
		{"privileged permission", KindDNS, "127.0.0.1:53", syscall.EACCES, "", privMatch, privExclude},
		{"high-port permission", KindHTTP, "127.0.0.1:8080", syscall.EACCES, "", "예약", "53번"},
		{"permission with known owner", KindHTTP, "127.0.0.1:8080", syscall.EACCES, "svc.exe, PID 7", "svc.exe, PID 7", ""},
		{"in use", KindHTTP, "127.0.0.1:8080", syscall.EADDRINUSE, "", "이미 쓰고 있어요", ""},
		{"in use names owner", KindHTTP, "127.0.0.1:8080", syscall.EADDRINUSE, "app.exe, PID 42", "다른 프로그램(app.exe, PID 42)이", ""},
		// The DNS listener must not be told to change port: OS resolvers only
		// query 53, so the way out is closing the other program or proxy mode.
		{"dns in use", KindDNS, "127.0.0.1:53", syscall.EADDRINUSE, "", "'프록시' 모드", "다른 포트로"},
		{"dns in use explains 53", KindDNS, "127.0.0.1:53", syscall.EADDRINUSE, "", "53번 포트로만", ""},
		{"dns in use names owner", KindDNS, "127.0.0.1:53", syscall.EADDRINUSE,
			"dnscrypt-proxy.exe, PID 11816, SecretDNS.exe 에서 실행됨", "dnscrypt-proxy.exe, PID 11816, SecretDNS.exe 에서 실행됨", ""},
		{"dns in use non-53", KindDNS, "127.0.0.1:5353", syscall.EADDRINUSE, "", "'프록시' 모드", "53번 포트로만"},
		{"other", KindHTTP, "127.0.0.1:8080", errors.New("some other failure"), "", "실패", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := func(string, string) string { return tc.owner }
			got := classifyBindErrWith(tc.kind, tc.addr, tc.err, owner)
			if !strings.Contains(got, tc.match) {
				t.Fatalf("classifyBindErr(%v) = %q, want substring %q", tc.err, got, tc.match)
			}
			if tc.exclude != "" && strings.Contains(got, tc.exclude) {
				t.Fatalf("classifyBindErr(%v) = %q, must not contain %q", tc.err, got, tc.exclude)
			}
		})
	}
}

// TestClassifyBindErrPassesNetwork checks the owner lookup is told which socket
// table to search, taken from the failed listen's network.
func TestClassifyBindErrPassesNetwork(t *testing.T) {
	var gotNet, gotAddr string
	owner := func(network, addr string) string { gotNet, gotAddr = network, addr; return "" }
	err := &net.OpError{Op: "listen", Net: "udp", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
	classifyBindErrWith(KindDNS, "127.0.0.1:53", err, owner)
	if gotNet != "udp" || gotAddr != "127.0.0.1:53" {
		t.Fatalf("owner lookup got (%q, %q), want (udp, 127.0.0.1:53)", gotNet, gotAddr)
	}
}

// TestClassifyBindErrRealConflict reproduces the reported failure with a real
// socket instead of a hand-made errno: on Windows the OS returns WSAEADDRINUSE,
// which the portable syscall.EADDRINUSE never matched, so the user saw raw
// English instead of the friendly message. On Windows the holder (this test
// process) must also be named.
func TestClassifyBindErrRealConflict(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("first bind: %v", err)
	}
	defer func() { _ = pc.Close() }()
	addr := pc.LocalAddr().String()

	pc2, err := net.ListenPacket("udp", addr)
	if err == nil {
		_ = pc2.Close()
		t.Skip("OS allowed a second bind on the same UDP address")
	}
	got := classifyBindErr(KindDNS, addr, err)
	if !strings.Contains(got, "이미 쓰고 있어요") {
		t.Fatalf("real conflict not classified as in-use: %q", got)
	}
	if runtime.GOOS == "windows" && !strings.Contains(got, "PID "+strconv.Itoa(os.Getpid())) {
		t.Fatalf("owner (this process) not named: %q", got)
	}
}

// TestUnwrapListenErr verifies the redundant "listen tcp <addr>:" wrapper is
// stripped so the friendly message does not repeat the address.
func TestUnwrapListenErr(t *testing.T) {
	wrapped := &net.OpError{Op: "listen", Net: "tcp", Err: errors.New("bind: cannot assign")}
	got := classifyBindErrWith("http", "127.0.0.1:8080", wrapped, noOwner)
	if strings.Count(got, "127.0.0.1:8080") != 1 {
		t.Fatalf("address should appear exactly once, got %q", got)
	}
}

func TestIsClosed(t *testing.T) {
	if !isClosed(net.ErrClosed) {
		t.Fatalf("isClosed(net.ErrClosed) = false, want true")
	}
	if isClosed(errors.New("nope")) {
		t.Fatalf("isClosed(other) = true, want false")
	}
}
