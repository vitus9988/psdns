// Package autostart registers and queries per-user OS login-item entries so the
// psdns GUI launches automatically when the user logs in. It is GUI-only but
// deliberately CGO-free (pure Go + golang.org/x/sys/windows/registry on Windows)
// and requires no administrator privileges on any supported OS:
//   - macOS:   ~/Library/LaunchAgents/io.github.vitus9988.psdns.plist
//   - Windows: HKCU\Software\Microsoft\Windows\CurrentVersion\Run (value "psdns")
//   - Linux:   $XDG_CONFIG_HOME/autostart/psdns.desktop
package autostart

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
)

const (
	// LaunchFlag is passed by OS login launchers so cmd/psdns-gui distinguishes
	// an automatic login start from a manual user launch.
	LaunchFlag = "--autostart"
)

// Status reports the current OS login-item registration state.
type Status struct {
	Supported   bool   // whether per-user autostart is supported in this environment
	Enabled     bool   // login item is registered and active
	BlockedByOS bool   // entry exists but was disabled externally (OS settings / Task Manager)
	Executable  string // registered executable path, when present
	Notice      string // optional Korean guidance (e.g. OS-level disable)
}

// Test seams: swapped by unit tests so autostart logic can be exercised
// hermetically without touching the host's real login items or executable.
var (
	osExecutable = os.Executable
	evalSymlinks = filepath.EvalSymlinks
	statFile     = os.Stat

	osSupported = supported
	osStatus    = status
	osEnable    = enable
	osDisable   = disable
)

// Supported reports whether per-user login-item registration is available on
// this OS and session (e.g. a graphical session on Linux).
func Supported() bool { return osSupported() }

// GetStatus inspects the OS login-item state for psdns.
func GetStatus() (Status, error) {
	if !osSupported() {
		return Status{Supported: false}, nil
	}
	return osStatus()
}

// Enable registers the currently running executable to launch with LaunchFlag
// at user login. Running from a macOS Gatekeeper App Translocation mount is
// refused because that randomized path disappears after reboot.
func Enable() error {
	if !osSupported() {
		return errors.New("이 환경에서는 자동 실행 등록을 지원하지 않아요")
	}
	exe, err := resolveCurrentExecutable()
	if err != nil {
		return err
	}
	return osEnable(exe)
}

// Disable removes the OS login-item registration. It is idempotent when already
// absent or on unsupported platforms.
func Disable() error {
	if !osSupported() {
		return nil
	}
	return osDisable()
}

// Sync refreshes an existing active login-item entry when the app has been
// moved to a different folder (e.g. Downloads -> /Applications). It is a no-op
// when autostart is off, externally disabled, running from an ephemeral build
// or AppTranslocation path, or already pointing at the current executable.
func Sync() (updated bool, err error) {
	if !osSupported() {
		return false, nil
	}
	st, err := osStatus()
	if err != nil || !st.Enabled || st.BlockedByOS {
		return false, err
	}
	exe, err := resolveCurrentExecutable()
	if err != nil || isGoBuildTemp(exe) {
		return false, nil
	}
	if pathsEqualForOS(st.Executable, exe, runtime.GOOS) {
		return false, nil
	}
	if err := osEnable(exe); err != nil {
		return false, err
	}
	return true, nil
}

// HasLaunchFlag reports whether args contains LaunchFlag.
func HasLaunchFlag(args []string) bool {
	return slices.Contains(args, LaunchFlag)
}

// StripLaunchFlag returns a copy of args with all LaunchFlag entries removed.
// Post-update relaunches use this so an autostarted session reopens visibly
// after a user-initiated update instead of hiding back into the tray.
func StripLaunchFlag(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a != LaunchFlag {
			out = append(out, a)
		}
	}
	return out
}

func resolveCurrentExecutable() (string, error) {
	exe, err := osExecutable()
	if err != nil {
		return "", fmt.Errorf("실행 파일 경로를 확인하지 못했어요: %w", err)
	}
	if resolved, err := evalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	if IsAppTranslocated(exe) {
		return "", errors.New("앱이 macOS 격리(임시) 경로에서 실행 중이라 자동 실행을 등록할 수 없어요. psdns.app 을 응용 프로그램 폴더 등으로 옮긴 뒤 다시 실행해 주세요")
	}
	fi, err := statFile(exe)
	if err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("실행 파일이 올바르지 않아요: %q", exe)
	}
	return exe, nil
}
