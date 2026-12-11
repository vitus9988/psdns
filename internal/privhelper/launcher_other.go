//go:build !darwin

package privhelper

import (
	"context"
	"errors"
	"net"
	"os"
)

// Supported is false on non-macOS platforms: Windows can bind :53 and edit
// HKCU WinINET without elevation, and Linux uses unprivileged gsettings.
func Supported() bool { return false }

func createPrivateSocketDir() (string, error) {
	dir, err := os.MkdirTemp("", "psdns-*")
	if err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	return dir, nil
}

func chmodSocket(_ string) error { return nil }

func launchPrivileged(_ context.Context, _, _ string) error {
	return errors.New("privhelper: privileged helper is only supported on macOS")
}

func detachAndServe(_ []string) error {
	return errors.New("privhelper: privileged helper is only supported on macOS")
}

func verifyPeerRoot(_ net.Conn) error { return nil }

func watchParentExit(_ int, _ <-chan struct{}) <-chan struct{} { return nil }
