//go:build windows

package privhelper

import (
	"errors"
	"os"
	"syscall"
)

const (
	wsaeacces     = syscall.Errno(10013)
	wsaeaddrinuse = syscall.Errno(10048)
)

func isAddrInUse(err error) bool {
	return errors.Is(err, wsaeaddrinuse) || errors.Is(err, syscall.EADDRINUSE)
}

func isAccessDenied(err error) bool {
	return errors.Is(err, wsaeacces) || errors.Is(err, syscall.EACCES) || errors.Is(err, os.ErrPermission)
}
