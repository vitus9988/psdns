package supervisor

import (
	"errors"
	"fmt"
	"net"
	"strconv"
)

var (
	// ErrAlreadyRunning is returned by Start (or SetConfig) when the supervisor
	// is already running.
	ErrAlreadyRunning = errors.New("supervisor: already running")
	// ErrNotRunning is returned by Stop when nothing is running.
	ErrNotRunning = errors.New("supervisor: not running")
	// ErrInvalidMode is returned by Start for an unknown mode.
	ErrInvalidMode = errors.New("supervisor: invalid mode")
)

// isClosed reports whether err is the benign "listener closed by Stop" error,
// which must not be surfaced to the user as a bind failure.
func isClosed(err error) bool { return errors.Is(err, net.ErrClosed) }

// classifyBindErr turns a raw listen/serve error into a friendly Korean message
// for the UI, naming the program that holds the port where the OS can tell
// (Windows; see portOwner).
func classifyBindErr(kind, addr string, err error) string {
	return classifyBindErrWith(kind, addr, err, portOwner)
}

// classifyBindErrWith is classifyBindErr with the port-owner lookup injected, so
// tests can pin it without mutating shared state that serve goroutines read.
//
// It detects the cases users actually hit — missing privilege and a port already
// in use. The errno test is per-OS (isAddrInUse/isAccessDenied): on Windows the
// portable syscall.EADDRINUSE/EACCES never match a real socket error, which is
// how a :53 conflict once surfaced as raw English "Only one usage of each socket
// address". The permission message is port-aware: on Unix a privileged port
// (e.g. :53) points at admin rights; otherwise a denial is a Windows reserved
// range (Hyper-V/WSL/Docker excluded port ranges), another program's exclusive
// bind, or a firewall rather than a privilege problem.
func classifyBindErrWith(kind, addr string, err error, owner func(network, addr string) string) string {
	switch {
	case isAccessDenied(err):
		if lowPortsNeedAdmin && isPrivilegedPort(addr) {
			return fmt.Sprintf("%s(%s) 주소를 열 권한이 없어요. 53번처럼 낮은 포트는 관리자 권한이 필요해요 — 5353같이 1024 이상 포트로 바꾸거나 관리자 권한으로 실행해 주세요.", addr, kind)
		}
		if who := owner(bindNetwork(err), addr); who != "" {
			return fmt.Sprintf("%s(%s) 주소를 열 수 없어요. 다른 프로그램(%s)이 이 포트를 독점하고 있어요 — 그 프로그램을 끄고 다시 켜 주세요.%s", addr, kind, who, otherRemedy(kind, addr))
		}
		return fmt.Sprintf("%s(%s) 주소를 열 권한이 없어요. Windows라면 예약된 포트 범위(Hyper-V·WSL·Docker)이거나 방화벽이 막은 것일 수 있어요.%s", addr, kind, otherRemedy(kind, addr))
	case isAddrInUse(err):
		holder := "다른 프로그램이"
		if who := owner(bindNetwork(err), addr); who != "" {
			holder = "다른 프로그램(" + who + ")이"
		}
		if kind == KindDNS {
			return fmt.Sprintf("%s(%s) 포트를 %s 이미 쓰고 있어요. 그 프로그램(다른 DNS 우회·광고 차단 도구 등)을 끄고 다시 켜 주세요.%s", addr, kind, holder, otherRemedy(kind, addr))
		}
		return fmt.Sprintf("%s(%s) 포트를 %s 이미 쓰고 있어요. 그 프로그램을 종료하거나 다른 포트로 바꿔 주세요.", addr, kind, holder)
	default:
		return fmt.Sprintf("%s(%s) 주소를 여는 데 실패했어요: %v", addr, kind, unwrapListenErr(err))
	}
}

// otherRemedy is the advice for when the blocker can't simply be removed. For
// the DNS listener, moving off 53 is no fix: OS resolvers only query port 53, so
// the real way out is running without the DNS server (proxy mode).
func otherRemedy(kind, addr string) string {
	if kind != KindDNS {
		return " 다른 포트로 바꿔 주세요."
	}
	s := ""
	if _, port, err := net.SplitHostPort(addr); err == nil && port == "53" {
		s = " 시스템 DNS는 53번 포트로만 동작해서 포트를 바꿔도 소용없어요."
	}
	return s + " DNS 없이 쓰려면 '프록시' 모드를 골라 주세요."
}

// bindNetwork returns the network ("udp"/"tcp") of a failed listen, or "" when
// err carries none, so the owner lookup knows which socket table to search.
func bindNetwork(err error) string {
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return opErr.Net
	}
	return ""
}

// isPrivilegedPort reports whether addr's port is in the privileged range
// (1–1023), which on Unix needs elevated rights to bind.
func isPrivilegedPort(addr string) bool {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return false
	}
	return p > 0 && p < 1024
}

// unwrapListenErr strips the redundant "listen tcp <addr>:" wrapper that the net
// package adds, so the friendly message (which already shows the address) does
// not repeat it.
func unwrapListenErr(err error) error {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err
	}
	return err
}
