//go:build windows

package supervisor

import (
	"errors"
	"os"
	"syscall"
)

// Winsock error codes (winerror.h). On Windows, syscall.EADDRINUSE/EACCES are
// values Go invents (APPLICATION_ERROR+n) that a socket call never returns, and
// syscall.Errno.Is does not map the WSA codes onto them or onto os.ErrPermission
// — so comparing against the portable names alone silently never matches here.
const (
	wsaeacces     = syscall.Errno(10013) // WSAEACCES: reserved/excluded port or exclusive bind by another process
	wsaeaddrinuse = syscall.Errno(10048) // WSAEADDRINUSE: "Only one usage of each socket address ..."
)

// lowPortsNeedAdmin is false: Windows has no privileged-port rule, so a denied
// :53 is a reserved range or another program's exclusive bind, never a missing
// admin right.
const lowPortsNeedAdmin = false

// isAddrInUse reports a bind failure because the address is already taken. The
// portable name is kept alongside the WSA code so callers that construct it
// directly (tests) classify the same on every OS.
func isAddrInUse(err error) bool {
	return errors.Is(err, wsaeaddrinuse) || errors.Is(err, syscall.EADDRINUSE)
}

// isAccessDenied reports a bind failure the OS refused on permission grounds.
func isAccessDenied(err error) bool {
	return errors.Is(err, wsaeacces) || errors.Is(err, syscall.EACCES) || errors.Is(err, os.ErrPermission)
}
