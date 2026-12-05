//go:build !windows

package supervisor

import (
	"errors"
	"os"
	"syscall"
)

// lowPortsNeedAdmin is true: Linux and macOS require elevated rights (or
// CAP_NET_BIND_SERVICE) to bind ports below 1024 such as :53.
const lowPortsNeedAdmin = true

// isAddrInUse reports a bind failure because the address is already taken.
func isAddrInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}

// isAccessDenied reports a bind failure the OS refused on permission grounds.
func isAccessDenied(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, os.ErrPermission)
}
